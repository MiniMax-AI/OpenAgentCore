// HostInputPreparation.assets: the attachment materializer the core calls for each image on a user
// input, a steered one included (the core calls materialize for both). The core tells the model the
// file at the returned path is the original, so the materializer makes that true: it attaches the
// posted bytes as a file of the session at that path, which the sandbox mounts when it starts and a
// running sandbox fetches before its next call. The image turn never waits for a sandbox. It also
// hands the core the bytes inline (inlineMedia.data), so a model that takes images sees them.

const DATA_URL = /^data:([^;]+);base64,(.*)$/s;
// Where a session's files live in its sandbox, as for a file a channel plugin attaches.
const UPLOADS = '/mnt/session/uploads/';

export function createAssetMaterializer(drive) {
  return {
    materialize: async ({ messageIndex, attachmentIndex, attachment }) => {
      const m = DATA_URL.exec(attachment?.dataUrl ?? '');
      if (!m) throw new Error('mcode asset materializer expects a base64 data URL attachment');
      if (!attachment.filePath?.startsWith(UPLOADS)) throw new Error('mcode asset materializer expects a path under the session uploads');
      const mimeType = attachment.mimeType || m[1];
      const data = m[2];
      const bytes = Buffer.from(data, 'base64');
      // Keyed by the path, which names the input event: a re-run attaches nothing new. The bytes go
      // re-encoded as padded base64, which the server decodes strictly, however they were posted.
      await drive.ports.files.attach(attachment.filePath, mimeType, bytes.toString('base64'));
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

// The image attachments a user.message input event carries, in builtin's input block shape
// ({type:'image', source:{type:'base64', media_type, data}}). Each becomes a core attachment whose
// path is derived from the input event (/mnt/session/uploads/sevt_<seq>/image-<n>.<ext>), so a
// re-run, or the same input steered into a turn, names the same file.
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
    const fileName = `image-${k}.${ext}`;
    out.push({
      type: 'image',
      mimeType: mediaType,
      fileName,
      filePath: `${UPLOADS}sevt_${seq}/${fileName}`,
      dataUrl: `data:${mediaType};base64,${b.source.data ?? ''}`,
    });
  }
  return out;
}
