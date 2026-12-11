package gobridge

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/syncthing/syncthing/lib/config"
	"github.com/syncthing/syncthing/lib/events"
	"github.com/syncthing/syncthing/lib/protocol"
)

// newSuspendClient returns a Client over the config stored in dataDir, the
// way a freshly started process sees it: whatever an earlier Client saved is
// there, nothing it kept in memory is. stop ends it like a process exit; call
// it before starting the next Client on the same dataDir.
func newSuspendClient(t *testing.T, dataDir string) (c *Client, stop func()) {
	t.Helper()
	devID := protocol.LocalDeviceID
	cfgPath := filepath.Join(dataDir, configFileName)
	cfg, _, err := config.Load(cfgPath, devID, events.NoopLogger)
	if os.IsNotExist(err) {
		cfg = config.Wrap(cfgPath, config.New(devID), devID, events.NoopLogger)
	} else if err != nil {
		t.Fatalf("load config: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = cfg.Serve(ctx)
	}()
	stop = sync.OnceFunc(func() {
		cancel()
		<-done
	})
	t.Cleanup(stop)
	return &Client{config: cfg, dataDir: dataDir}, stop
}

func addSuspendFolder(t *testing.T, c *Client, id string, paused bool) {
	t.Helper()
	path := t.TempDir()
	waiter, err := c.config.Modify(func(conf *config.Configuration) {
		conf.SetFolder(config.FolderConfiguration{
			ID:             id,
			Path:           path,
			FilesystemType: config.FilesystemTypeBasic,
			Paused:         paused,
		})
	})
	if err != nil {
		t.Fatalf("add folder %s: %v", id, err)
	}
	waiter.Wait()
	if err := c.config.Save(); err != nil {
		t.Fatalf("save config: %v", err)
	}
}

func pausedFolders(c *Client) map[string]bool {
	out := make(map[string]bool)
	for _, f := range c.config.FolderList() {
		out[f.ID] = f.Paused
	}
	return out
}

func wantPaused(t *testing.T, c *Client, when string, want map[string]bool) {
	t.Helper()
	got := pausedFolders(c)
	for id, paused := range want {
		if got[id] != paused {
			t.Errorf("%s: folder %q paused = %v, want %v", when, id, got[id], paused)
		}
	}
}

func TestSetSuspendedResumesOnlyWhatItPaused(t *testing.T) {
	c, _ := newSuspendClient(t, t.TempDir())
	addSuspendFolder(t, c, "syncing", false)
	addSuspendFolder(t, c, "user-paused", true)

	if err := c.SetSuspended(true); err != nil {
		t.Fatal(err)
	}
	wantPaused(t, c, "suspended", map[string]bool{"syncing": true, "user-paused": true})

	if err := c.SetSuspended(false); err != nil {
		t.Fatal(err)
	}
	wantPaused(t, c, "resumed", map[string]bool{"syncing": false, "user-paused": true})
}

// Regression test for siddarthkay/syncup#68. With "sync only on Wi-Fi" or
// "sync only when charging" on, leaving Wi-Fi / unplugging pauses every
// folder. If the daemon restarts before the condition is met again (Android
// killing the process, a daemon restart from settings), the folders have to
// come back when it is — they used to stay paused for good, because the
// record of which folders to resume only lived in memory.
func TestSetSuspendedSurvivesRestart(t *testing.T) {
	dataDir := t.TempDir()

	before, stop := newSuspendClient(t, dataDir)
	addSuspendFolder(t, before, "syncing", false)
	addSuspendFolder(t, before, "user-paused", true)
	if err := before.SetSuspended(true); err != nil {
		t.Fatal(err)
	}
	stop()

	after, stop := newSuspendClient(t, dataDir)
	wantPaused(t, after, "after restart", map[string]bool{"syncing": true, "user-paused": true})

	if err := after.SetSuspended(false); err != nil {
		t.Fatal(err)
	}
	wantPaused(t, after, "resumed after restart", map[string]bool{"syncing": false, "user-paused": true})

	if _, err := os.Stat(filepath.Join(dataDir, autoPausedFileName)); !os.IsNotExist(err) {
		t.Errorf("auto-paused record should be gone once folders are resumed (stat err = %v)", err)
	}

	// And nothing is left over to resume a folder the user pauses later.
	stop()
	later, _ := newSuspendClient(t, dataDir)
	waiter, err := later.config.Modify(func(conf *config.Configuration) {
		for i := range conf.Folders {
			conf.Folders[i].Paused = true
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	waiter.Wait()
	if err := later.SetSuspended(false); err != nil {
		t.Fatal(err)
	}
	wantPaused(t, later, "user paused everything", map[string]bool{"syncing": true, "user-paused": true})
}

// The process can also come back up while the condition still isn't met: the
// service then suspends again, with every folder already paused. That must
// not wipe the record of which ones to bring back.
func TestSetSuspendedAgainAfterRestartKeepsRecord(t *testing.T) {
	dataDir := t.TempDir()

	before, stop := newSuspendClient(t, dataDir)
	addSuspendFolder(t, before, "syncing", false)
	addSuspendFolder(t, before, "user-paused", true)
	if err := before.SetSuspended(true); err != nil {
		t.Fatal(err)
	}
	stop()

	stillOffWifi, stop := newSuspendClient(t, dataDir)
	if err := stillOffWifi.SetSuspended(true); err != nil {
		t.Fatal(err)
	}
	stop()

	backOnWifi, _ := newSuspendClient(t, dataDir)
	if err := backOnWifi.SetSuspended(false); err != nil {
		t.Fatal(err)
	}
	wantPaused(t, backOnWifi, "resumed", map[string]bool{"syncing": false, "user-paused": true})
}
