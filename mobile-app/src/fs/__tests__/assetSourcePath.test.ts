import { assetUriToPath } from '../assetSourcePath';

describe('assetUriToPath', () => {
  describe('iOS (percent-encoded NSURL strings)', () => {
    it('drops the playback-hint fragment PhotoKit appends to video URLs', () => {
      // Shape of AVURLAsset.url.absoluteString as returned by
      // PHImageManager.requestAVAsset on iOS 27.
      const uri =
        'file:///var/mobile/Media/DCIM/100APPLE/IMG_1913.MOV' +
        '#YnBsaXN0MDDRAQJfEBtSZWNvbW1lbmRlZEZvckltbWVyc2l2ZU1vZGUQAAgLKQAAAAAAAAEBAAAAAAAAAAMAAAAAAAAAAAAAAAAAAAAr';
      expect(assetUriToPath(uri, true)).toBe('/var/mobile/Media/DCIM/100APPLE/IMG_1913.MOV');
    });

    it('leaves a plain still-image URL alone apart from the scheme', () => {
      expect(assetUriToPath('file:///var/mobile/Media/DCIM/100APPLE/IMG_0001.HEIC', true)).toBe(
        '/var/mobile/Media/DCIM/100APPLE/IMG_0001.HEIC',
      );
    });

    it('decodes percent-escapes, including an escaped # or ? in the name', () => {
      expect(assetUriToPath('file:///var/mobile/Media/My%20Clip%20%231%3F.mov#frag', true)).toBe(
        '/var/mobile/Media/My Clip #1?.mov',
      );
    });

    it('drops a query string', () => {
      expect(assetUriToPath('file:///var/mobile/Media/a.mov?x=1#frag', true)).toBe(
        '/var/mobile/Media/a.mov',
      );
    });

    it('accepts the scheme-less path used for exported slow-motion videos', () => {
      const path = '/var/mobile/Containers/Data/Application/X/Library/Caches/MediaLibrary/slowMoVideo-7.mov';
      expect(assetUriToPath(path, true)).toBe(path);
    });

    it('falls back to the raw path when the escapes are malformed', () => {
      expect(assetUriToPath('file:///var/mobile/Media/100%.mov', true)).toBe(
        '/var/mobile/Media/100%.mov',
      );
    });

    it('rejects Photos asset identifiers', () => {
      expect(assetUriToPath('ph://C42C6F9E-E630-4973-8630-29FDA060EAAE/L0/001', true)).toBeNull();
      expect(assetUriToPath('assets-library://asset/asset.MOV?id=X&ext=MOV', true)).toBeNull();
    });
  });

  describe('Android (raw MediaStore paths)', () => {
    it('keeps #, ? and % that are part of the filename', () => {
      expect(assetUriToPath('file:///storage/emulated/0/DCIM/Camera/100% #1?.mp4', false)).toBe(
        '/storage/emulated/0/DCIM/Camera/100% #1?.mp4',
      );
    });

    it('rejects content URIs', () => {
      expect(assetUriToPath('content://media/external/video/media/42', false)).toBeNull();
    });
  });

  it('returns null for missing input', () => {
    expect(assetUriToPath(undefined, true)).toBeNull();
    expect(assetUriToPath(null, false)).toBeNull();
    expect(assetUriToPath('', true)).toBeNull();
  });
});
