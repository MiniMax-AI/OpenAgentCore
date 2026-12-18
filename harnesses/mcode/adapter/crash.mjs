// A test-only fault injector. With OAC_MCODE_CRASH_AT set to a boundary name, the driver SIGKILLs
// itself the first time it reaches that boundary. It is one-shot: a sentinel file created with
// O_EXCL marks that the crash already happened, so the respawned driver (which inherits the same
// environment) runs the boundary through and the session recovers. Without the env it is a no-op,
// so it is inert in production.
import { writeFileSync } from 'node:fs';

const AT = process.env.OAC_MCODE_CRASH_AT || '';
const SENTINEL = process.env.OAC_MCODE_CRASH_SENTINEL || '';

export function maybeCrash(point) {
  if (!AT || AT !== point) return;
  if (SENTINEL) {
    try {
      writeFileSync(SENTINEL, point, { flag: 'wx' });
    } catch {
      return; // the sentinel exists: this boundary already crashed once, so run through now.
    }
  }
  process.kill(process.pid, 'SIGKILL');
}
