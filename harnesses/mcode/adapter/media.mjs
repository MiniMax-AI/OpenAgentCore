// HostInputPreparation.assets: the attachment materializer the core calls for each image on a user
// input. It is pure: it hands the core the image bytes inline (inlineMedia.data) and writes nothing
// to the sandbox, so an image turn never waits for a sandbox, as on builtin. The core then inlines
// the image in the user record when the model takes images, or leaves a path reminder when it does
// not. A steered image takes the same path (the core calls materialize for both).

const DATA_URL = /^data:([^;]+);base64,(.*)$/s;

export function createAssetMaterializer() {
  return {
    materialize: async ({ messageIndex, attachmentIndex, attachment }) => {
      const m = DATA_URL.exec(attachment?.dataUrl ?? '');
      if (!m) throw new Error('mcode asset materializer expects a base64 data URL attachment');
      const mimeType = attachment.mimeType || m[1];
      const data = m[2];
      return {
        // A non-empty filePath is required; the bytes travel in inlineMedia, so nothing is read
        // from it. It is the attachment's own name, not a sandbox path.
        filePath: attachment.fileName,
        fileName: attachment.fileName,
        mimeType,
        kind: 'image',
        inlineMedia: { id: `${messageIndex}-${attachmentIndex}`, sizeBytes: Buffer.from(data, 'base64').length, data },
      };
    },
  };
}

// The image attachments a user.message input event carries, in builtin's input block shape
// ({type:'image', source:{type:'base64', media_type, data}}). Each becomes a core attachment whose
// fileName is derived from the input seq, so the core's reminder names a stable path.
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
    out.push({
      type: 'image',
      mimeType: mediaType,
      fileName: `${seq}-${k}.${ext}`,
      dataUrl: `data:${mediaType};base64,${b.source.data ?? ''}`,
    });
    k += 1;
  }
  return out;
}
