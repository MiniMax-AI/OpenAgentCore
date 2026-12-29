import assert from 'node:assert/strict';
import test from 'node:test';

import { createEventPorts } from '../adapter/events.mjs';

function capturePreviews() {
  const frames = [];
  const drive = {
    ref: { sessionId: 'session', threadId: 'main' },
    ports: {
      previews: {
        append: async (_sessionId, batch) => frames.push(...batch),
      },
    },
  };
  const { events } = createEventPorts(() => drive);
  const project = (chunk) => events.projectors.stream.projectRuntimeEvent({
    event: {
      type: 1,
      payload: { stream_resp: JSON.stringify({ type: 6, agent_message_chunk: chunk }) },
    },
  });
  return { frames, project };
}

test('ignored tool chunks do not consume the next preview start', async () => {
  const { frames, project } = capturePreviews();

  await project({
    msg_id: 'message',
    chunk_index: 0,
    tool_calls: [{ tool_call_id: 'tool-call', tool_name: 'lookup', tool_call_status: 4 }],
  });
  assert.deepEqual(frames, []);

  await project({ msg_id: 'message', chunk_index: 1, msg_content: 'Found it' });
  await project({ msg_id: 'message', chunk_index: 2, msg_content: '.' });
  await project({ msg_id: 'message', chunk_index: 3, finish: true });

  assert.deepEqual(frames, [
    { type: 'start', msg_id: 'message', index: 0 },
    { type: 'text_start', msg_id: 'message', index: 0 },
    { type: 'text_delta', msg_id: 'message', index: 0, delta: 'Found it' },
    { type: 'text_delta', msg_id: 'message', index: 0, delta: '.' },
    { type: 'done', msg_id: 'message', index: 0 },
  ]);
});

test('empty thinking and text chunks leave the first thinking block unstarted', async () => {
  const { frames, project } = capturePreviews();

  await project({ msg_id: 'message', chunk_index: 0, thinking_content: '' });
  await project({ msg_id: 'message', chunk_index: 1, msg_content: '' });
  assert.deepEqual(frames, []);

  await project({ msg_id: 'message', chunk_index: 2, thinking_content: 'Considering' });
  await project({ msg_id: 'message', chunk_index: 3, finish: true });

  assert.deepEqual(frames, [
    { type: 'start', msg_id: 'message', index: 0 },
    { type: 'thinking_start', msg_id: 'message', index: 0 },
    { type: 'thinking_delta', msg_id: 'message', index: 0, delta: 'Considering' },
    { type: 'done', msg_id: 'message', index: 0 },
  ]);
});

test('a finish-only message still emits a complete preview boundary', async () => {
  const { frames, project } = capturePreviews();
  await project({ msg_id: 'message', chunk_index: 0, finish: true });
  assert.deepEqual(frames, [
    { type: 'start', msg_id: 'message', index: 0 },
    { type: 'done', msg_id: 'message', index: 0 },
  ]);
});
