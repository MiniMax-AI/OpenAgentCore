// Runs in the sandbox on the copy of one memory store. It prints what the copy holds or, with
// OAC_MEMORY_APPLY, carries out the result of a sync, read from stdin, and records what the two
// then agree on.
const fs = require("fs"), path = require("path"), crypto = require("crypto");
const store = process.env.OAC_MEMORY_STORE;
const rootfs = fs.realpathSync(process.env.OAC_FAKE_ROOTFS || "/");
const root = path.join(rootfs, process.env.OAC_MEMORY_MOUNT);
const beside = (suffix) => path.join(path.dirname(root), `.${path.basename(root)}.${suffix}`);

function scan() {
  let record;
  try {
    record = JSON.parse(fs.readFileSync(beside("json"), "utf8"));
  } catch {}
  // What was read-only, or a copy of another store, is not a copy of this one.
  if (record && record.store !== store) fs.rmSync(root, { recursive: true, force: true });
  if (!fs.lstatSync(root, { throwIfNoEntry: false })?.isDirectory()) {
    // The copy starts over. Its record goes first: with one, the new and empty directory would
    // read as if every memory had been deleted in it.
    record = undefined;
    fs.rmSync(beside("json"), { force: true });
    fs.rmSync(root, { force: true });
    fs.mkdirSync(root, { recursive: true });
  }
  inside();
  const found = { base: record?.base ?? {}, seq: record?.seq ?? 0, files: {}, unread: [] };
  const text = new TextDecoder("utf-8", { fatal: true, ignoreBOM: true });
  const walk = (dir) => {
    for (const entry of fs.readdirSync(path.join(root, dir), { withFileTypes: true })) {
      const name = `${dir}/${entry.name}`, file = path.join(root, name);
      try {
        if (entry.isDirectory()) walk(name);
        else if (!entry.isFile() || fs.lstatSync(file).size > 102400) throw new Error("not a memory");
        else found.files[name] = text.decode(fs.readFileSync(file));
      } catch {
        found.unread.push(name);
      }
    }
  };
  walk("");
  // Changes that were cut short: those that did get made are the store's, not the agent's.
  for (const change of record?.changes ?? []) {
    if (hash(path.join(root, change.path)) === change.sha256) agree(found.base, change);
  }
  return found;
}

function apply({ base, seq, changes = [] }) {
  inside();
  replace(beside("json"), JSON.stringify({ store, seq, base, changes: changes.map((c) => ({ path: c.path, sha256: c.sha256 })) }));
  let failed = 0;
  for (const change of changes) {
    const file = path.join(root, change.path);
    try {
      // A symlink on the way could lead out of the mount.
      let dir = root;
      for (const name of change.path.split("/").slice(1, -1)) {
        dir = path.join(dir, name);
        if (!fs.existsSync(dir)) fs.mkdirSync(dir);
        if (!fs.lstatSync(dir).isDirectory()) throw new Error("not a directory");
      }
      if (fs.lstatSync(file, { throwIfNoEntry: false })?.isDirectory()) fs.rmdirSync(file);
      const now = hash(file);
      if (now === undefined) throw new Error("not a file");
      if (now !== change.was) continue; // written since the scan: the next sync looks again
      if (change.sha256) replace(file, change.content);
      else fs.unlinkSync(file);
      agree(base, change);
      if (!change.sha256) {
        try {
          for (; dir !== root; dir = path.dirname(dir)) fs.rmdirSync(dir);
        } catch {}
      }
    } catch {
      failed++;
    }
  }
  replace(beside("json"), JSON.stringify({ store, seq, base }));
  return { failed };
}

// hash is a file's SHA-256, "" for no file and undefined for what is not a file.
function hash(file) {
  const stat = fs.lstatSync(file, { throwIfNoEntry: false });
  if (!stat) return "";
  return stat.isFile() ? crypto.createHash("sha256").update(fs.readFileSync(file)).digest("hex") : undefined;
}

function agree(base, { path, sha256 }) {
  if (sha256) base[path] = sha256;
  else delete base[path];
}

function inside() {
  if (fs.realpathSync(root) !== root) throw new Error("the memory mount leads somewhere else");
}

function replace(file, content) {
  fs.rmSync(beside("new"), { force: true });
  fs.writeFileSync(beside("new"), content, { flag: "wx" });
  fs.renameSync(beside("new"), file);
}

process.stdout.write(JSON.stringify(process.env.OAC_MEMORY_APPLY ? apply(JSON.parse(fs.readFileSync(0, "utf8"))) : scan()));
