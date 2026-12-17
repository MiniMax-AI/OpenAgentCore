export class OwnershipLostError extends Error {
  constructor(ref = { sessionId: 'unknown', threadId: 'main' }, message = 'lease lost or cancelled') {
    super(message);
    this.name = 'OwnershipLostError';
    this.ref = ref;
  }
}

export class InvalidInputError extends Error {
  constructor(message = 'invalid input') {
    super(message);
    this.name = 'InvalidInputError';
  }
}

export class ToolCallClosedError extends Error {
  constructor(ref = { sessionId: 'unknown', threadId: 'main' }, toolUseId = '', message = 'tool call already closed') {
    super(message);
    this.name = 'ToolCallClosedError';
    this.ref = ref;
    this.toolUseId = toolUseId;
  }
}
