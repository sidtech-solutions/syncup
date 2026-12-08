/**
 * Turn a media-library asset URI into a plain filesystem path that the Go
 * bridge can open. Returns null when the URI does not name a file at all
 * (`ph://`, `assets-library://`, `content://`), so callers never hand an
 * opaque asset id to a filesystem copy.
 *
 * `percentEncoded` describes how the platform built the string:
 *
 * - iOS returns `NSURL.absoluteString`. It is percent-encoded, and for
 *   videos PhotoKit appends a `#<base64 plist>` fragment of playback hints
 *   to the file URL. Neither belongs to the on-disk name, so both have to
 *   go before the path is usable.
 * - Android concatenates `file://` with the raw MediaStore path. A literal
 *   `#`, `?` or `%` there is part of the filename and must be kept.
 */
export function assetUriToPath(
  uri: string | null | undefined,
  percentEncoded: boolean,
): string | null {
  if (!uri) return null;

  let path = uri.startsWith('file://') ? uri.slice('file://'.length) : uri;
  if (!path.startsWith('/')) return null;
  if (!percentEncoded) return path;

  const end = path.search(/[?#]/);
  if (end >= 0) path = path.slice(0, end);
  try {
    return decodeURIComponent(path);
  } catch {
    // Not valid percent-encoding after all; the raw string is the best guess.
    return path;
  }
}
