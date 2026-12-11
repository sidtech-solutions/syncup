import { SyncthingClient } from '../syncthing';

interface Call {
  url: string;
  method: string;
  body: unknown;
}

// Stands in for the daemon: serves `folder` on GET and records every request.
function mockDaemon(folder: Record<string, unknown> | null) {
  const calls: Call[] = [];
  const fetchMock = jest.fn(async (url: string, init?: RequestInit) => {
    const method = init?.method ?? 'GET';
    calls.push({ url, method, body: init?.body ? JSON.parse(String(init.body)) : undefined });
    if (method === 'GET') {
      if (!folder) return new Response('folder not found', { status: 404 });
      return new Response(JSON.stringify(folder), {
        status: 200,
        headers: { 'content-type': 'application/json; charset=utf-8' },
      });
    }
    return new Response('', { status: 200 });
  });
  global.fetch = fetchMock as unknown as typeof fetch;
  return calls;
}

const client = () => new SyncthingClient({ guiAddress: '127.0.0.1:8384', apiKey: 'key' });

// what the daemon holds for a device folder picked through the system picker
const safFolder = {
  id: 'photos',
  label: 'Photos',
  filesystemType: 'saf',
  path: 'content://com.android.externalstorage.documents/tree/primary%3APhotos',
  rescanIntervalS: 60,
  fsWatcherEnabled: false,
  paused: false,
  // settings the app has no model for still have to survive
  maxConflicts: 3,
  versioning: { type: '', params: {}, cleanupIntervalS: 3600, fsPath: '', fsType: 'basic' },
};

describe('SyncthingClient.patchFolder', () => {
  const realFetch = global.fetch;
  afterEach(() => {
    global.fetch = realFetch;
  });

  it('writes the whole folder back, changing only what was asked', async () => {
    const calls = mockDaemon(safFolder);

    await client().patchFolder('photos', { paused: true });

    expect(calls.map(c => `${c.method} ${c.url}`)).toEqual([
      'GET http://127.0.0.1:8384/rest/config/folders/photos',
      'PUT http://127.0.0.1:8384/rest/config/folders/photos',
    ]);
    expect(calls[1].body).toEqual({ ...safFolder, paused: true });
  });

  // syncthing's PATCH resets filesystemType, rescanIntervalS, fsWatcherEnabled
  // and friends to their defaults before applying the body, which broke device
  // folders on every pause, share or versioning change
  it('never sends a partial PATCH', async () => {
    const calls = mockDaemon(safFolder);

    await client().patchFolder('photos', {
      versioning: {
        type: 'simple',
        params: { keep: '5' },
        cleanupIntervalS: 3600,
        fsPath: '',
        fsType: 'basic',
      },
    });

    expect(calls.some(c => c.method === 'PATCH')).toBe(false);
    const sent = calls[1].body as typeof safFolder;
    expect(sent.filesystemType).toBe('saf');
    expect(sent.rescanIntervalS).toBe(60);
    expect(sent.fsWatcherEnabled).toBe(false);
    expect(sent.maxConflicts).toBe(3);
    expect(sent.versioning.type).toBe('simple');
  });

  it('escapes the folder id', async () => {
    const calls = mockDaemon({ ...safFolder, id: 'my folder/1' });

    await client().patchFolder('my folder/1', { paused: true });

    expect(calls[0].url).toBe('http://127.0.0.1:8384/rest/config/folders/my%20folder%2F1');
    expect(calls[1].url).toBe(calls[0].url);
  });

  it('writes nothing when the folder cannot be read', async () => {
    const calls = mockDaemon(null);

    await expect(client().patchFolder('gone', { paused: true })).rejects.toThrow();

    expect(calls.map(c => c.method)).toEqual(['GET']);
  });
});
