// HostInputPreparation.assets: the attachment materializer the core calls for each image on a user
// input, a steered one included (the core calls materialize for both). The core tells the model the
// file at the returned path is the original, so the materializer makes that true: it attaches the
// posted bytes as a file of the session at that path, which the sandbox mounts when it starts and a
// running sandbox fetches before its next call. The image turn never waits for a sandbox. It also
// hands the core the bytes inline (inlineMedia.data), so a model that takes images sees them.
//
// An image block that names its file of the session (mount_path) is that file: the attach finds
// it by its path and attaches no copy.

import { posix } from 'node:path';

const DATA_URL = /^data:([^;]+);base64,(.*)$/s;
const UPLOADS = '/mnt/session/uploads/';

// A path the server takes for a file of the session, or ''.
const sessionFile = (p) => (typeof p === 'string' && p.startsWith(UPLOADS) && posix.normalize(p) === p && !/[\\\0]|\/$/.test(p) ? p : '');

export function createAssetMaterializer(drive) {
  return {
    materialize: async ({ messageIndex, attachmentIndex, attachment }) => {
      const m = DATA_URL.exec(attachment?.dataUrl ?? '');
      if (!m) throw new Error('mcode asset materializer expects a base64 data URL attachment');
      if (!attachment.filePath?.startsWith(UPLOADS)) throw new Error('mcode asset materializer expects a path under the session uploads');
      const mimeType = attachment.mimeType || m[1];
      const data = m[2];
      const bytes = Buffer.from(data, 'base64');
      await drive.ports.files.attach(attachment.filePath, mimeType, bytes);
      return {
        filePath: attachment.filePath,
        fileName: attachment.fileName,
        mimeType,
        kind: 'image',
        inlineMedia: { id: `${messageIndex}-${attachmentIndex}`, sizeBytes: bytes.length, data },
      };
    },
  };
}

export function imageAttachments(inputEvent) {
  const body = inputEvent?.body || {};
  const blocks = Array.isArray(body.content) ? body.content : [];
  const seq = inputEvent?.seq;
  const out = [];
  let k = 0;
  for (const b of blocks) {
    if (b?.type !== 'image' || b.source?.type !== 'base64') continue;
    const mediaType = b.source.media_type || 'image/png';
    const ext = (mediaType.split('/')[1] || 'png').split('+')[0];
    k += 1;
    const named = sessionFile(b.mount_path);
    const fileName = named ? posix.basename(named) : `image-${k}.${ext}`;
    out.push({
      type: 'image',
      mimeType: mediaType,
      fileName,
      filePath: named || `${UPLOADS}sevt_${seq}/${fileName}`,
      dataUrl: `data:${mediaType};base64,${b.source.data ?? ''}`,
    });
  }
  return out;
}
