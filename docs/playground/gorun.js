// go-borrow playground runner: compiles and runs a Go program in a Web Worker.
//
// The real Go toolchain does the work. cmd/compile and cmd/link are built for
// GOOS=js GOARCH=wasm (compile.wasm.gz, link.wasm.gz), and the packages a
// program may import are precompiled for js/wasm (gopkg.bin.gz). A run:
//
//   1. writes main.go into an in-memory filesystem next to the packages,
//   2. runs compile.wasm, then link.wasm, producing main.wasm,
//   3. runs main.wasm and streams its stdout and stderr to the page.
//
// Messages in:  {type: "run", id, src}
// Messages out: {type: "status", id, text}
//               {type: "stdout" | "stderr", id, text}  (program output)
//               {type: "done", id, phase: "compile" | "link" | "run", exitCode, output, ms}
//               {type: "error", id, message}           (runner failure)
//
// The page kills the worker to stop a program, so a run never needs to be
// interrupted from inside.
"use strict";

// --- In-memory filesystem in the shape of Node's fs, as wasm_exec.js and
// syscall/fs_js.go use it: callback style, numeric fds, errors with .code.

const S_IFDIR = 0o040000;
const S_IFREG = 0o100000;
const O = { O_WRONLY: 1, O_RDWR: 2, O_CREAT: 64, O_EXCL: 128, O_TRUNC: 512, O_APPEND: 1024, O_DIRECTORY: 65536 };

function fsError(code) {
  const err = new Error(code);
  err.code = code;
  return err;
}

class MemFS {
  constructor() {
    this.constants = O;
    this.nodes = new Map(); // absolute path -> node
    this.fds = new Map();
    this.nextFd = 3;
    this.nextIno = 1;
    this.cwd = "/";
    this.onOutput = () => {}; // (fd, Uint8Array) for fds 1 and 2
    this.mkdirAll("/");
  }

  resolve(path) {
    const parts = (path.startsWith("/") ? path : `${this.cwd}/${path}`).split("/");
    const out = [];
    for (const p of parts) {
      if (p === "" || p === ".") continue;
      if (p === "..") out.pop();
      else out.push(p);
    }
    return "/" + out.join("/");
  }

  parent(path) {
    const i = path.lastIndexOf("/");
    return i <= 0 ? "/" : path.slice(0, i);
  }

  newNode(dir, data) {
    const now = Date.now();
    return { dir, data: data || new Uint8Array(0), size: data ? data.length : 0, shared: !!data, ino: this.nextIno++, mtimeMs: now };
  }

  mkdirAll(path) {
    path = this.resolve(path);
    if (this.nodes.has(path)) return;
    if (path !== "/") this.mkdirAll(this.parent(path));
    this.nodes.set(path, this.newNode(true));
  }

  // writeFile adds a file whose bytes are shared, not copied, until written.
  writeFile(path, data) {
    path = this.resolve(path);
    this.mkdirAll(this.parent(path));
    this.nodes.set(path, this.newNode(false, data));
  }

  readFile(path) {
    const n = this.nodes.get(this.resolve(path));
    return n && !n.dir ? n.data.subarray(0, n.size) : null;
  }

  removeTree(path) {
    path = this.resolve(path);
    for (const p of [...this.nodes.keys()]) {
      if (p === path || p.startsWith(path + "/")) this.nodes.delete(p);
    }
  }

  statNode(node) {
    return {
      dev: 1, ino: node.ino, mode: node.dir ? S_IFDIR | 0o755 : S_IFREG | 0o644, nlink: 1,
      uid: 0, gid: 0, rdev: 0, size: node.dir ? 0 : node.size, blksize: 4096,
      blocks: Math.ceil(node.size / 512), atimeMs: node.mtimeMs, mtimeMs: node.mtimeMs, ctimeMs: node.mtimeMs,
      isDirectory: () => node.dir,
    };
  }

  grow(node, need) {
    if (node.shared || need > node.data.length) {
      const buf = new Uint8Array(Math.max(need, node.shared ? node.size : node.data.length * 2, 1024));
      buf.set(node.data.subarray(0, node.size));
      node.data = buf;
      node.shared = false;
    }
  }

  // Node-style API.

  open(path, flags, mode, cb) {
    path = this.resolve(path);
    let node = this.nodes.get(path);
    if (node && flags & O.O_CREAT && flags & O.O_EXCL) return cb(fsError("EEXIST"));
    if (!node) {
      if (!(flags & O.O_CREAT)) return cb(fsError("ENOENT"));
      const dir = this.nodes.get(this.parent(path));
      if (!dir || !dir.dir) return cb(fsError("ENOENT"));
      node = this.newNode(false);
      this.nodes.set(path, node);
    }
    if (flags & O.O_DIRECTORY && !node.dir) return cb(fsError("ENOTDIR"));
    if (node.dir && flags & (O.O_WRONLY | O.O_RDWR)) return cb(fsError("EISDIR"));
    if (flags & O.O_TRUNC && !node.dir) {
      node.size = 0;
      node.mtimeMs = Date.now();
    }
    const fd = this.nextFd++;
    this.fds.set(fd, { node, pos: 0, flags });
    cb(null, fd);
  }

  close(fd, cb) {
    if (!this.fds.delete(fd)) return cb(fsError("EBADF"));
    cb(null);
  }

  read(fd, buf, offset, length, position, cb) {
    const f = this.fds.get(fd);
    if (fd === 0) return cb(null, 0); // empty stdin
    if (!f) return cb(fsError("EBADF"));
    if (f.node.dir) return cb(fsError("EISDIR"));
    const pos = position === null || position === undefined ? f.pos : position;
    const n = Math.max(0, Math.min(length, f.node.size - pos));
    buf.set(f.node.data.subarray(pos, pos + n), offset);
    if (position === null || position === undefined) f.pos += n;
    cb(null, n);
  }

  writeSync(fd, buf) {
    if (fd === 1 || fd === 2) {
      this.onOutput(fd, buf.slice());
      return buf.length;
    }
    throw fsError("EBADF");
  }

  write(fd, buf, offset, length, position, cb) {
    if (fd === 1 || fd === 2) {
      this.onOutput(fd, buf.slice(offset, offset + length));
      return cb(null, length);
    }
    const f = this.fds.get(fd);
    if (!f) return cb(fsError("EBADF"));
    const node = f.node;
    let pos = position === null || position === undefined ? f.pos : position;
    if (f.flags & O.O_APPEND) pos = node.size;
    this.grow(node, pos + length);
    node.data.set(buf.subarray(offset, offset + length), pos);
    node.size = Math.max(node.size, pos + length);
    node.mtimeMs = Date.now();
    if (position === null || position === undefined) f.pos = pos + length;
    cb(null, length);
  }

  fstat(fd, cb) {
    const f = this.fds.get(fd);
    if (!f) return cb(fsError("EBADF"));
    cb(null, this.statNode(f.node));
  }

  stat(path, cb) {
    const node = this.nodes.get(this.resolve(path));
    if (!node) return cb(fsError("ENOENT"));
    cb(null, this.statNode(node));
  }

  lstat(path, cb) { this.stat(path, cb); }

  readdir(path, cb) {
    path = this.resolve(path);
    const node = this.nodes.get(path);
    if (!node) return cb(fsError("ENOENT"));
    if (!node.dir) return cb(fsError("ENOTDIR"));
    const prefix = path === "/" ? "/" : path + "/";
    const names = [];
    for (const p of this.nodes.keys()) {
      if (p !== path && p.startsWith(prefix) && !p.slice(prefix.length).includes("/")) names.push(p.slice(prefix.length));
    }
    cb(null, names.sort());
  }

  mkdir(path, perm, cb) {
    path = this.resolve(path);
    if (this.nodes.has(path)) return cb(fsError("EEXIST"));
    const dir = this.nodes.get(this.parent(path));
    if (!dir || !dir.dir) return cb(fsError("ENOENT"));
    this.nodes.set(path, this.newNode(true));
    cb(null);
  }

  unlink(path, cb) {
    path = this.resolve(path);
    const node = this.nodes.get(path);
    if (!node) return cb(fsError("ENOENT"));
    if (node.dir) return cb(fsError("EISDIR"));
    this.nodes.delete(path);
    cb(null);
  }

  rmdir(path, cb) {
    path = this.resolve(path);
    const node = this.nodes.get(path);
    if (!node) return cb(fsError("ENOENT"));
    if (!node.dir) return cb(fsError("ENOTDIR"));
    let empty = true;
    this.readdir(path, (_, names) => { empty = names.length === 0; });
    if (!empty) return cb(fsError("ENOTEMPTY"));
    this.nodes.delete(path);
    cb(null);
  }

  rename(from, to, cb) {
    from = this.resolve(from);
    to = this.resolve(to);
    if (!this.nodes.has(from)) return cb(fsError("ENOENT"));
    for (const [p, n] of [...this.nodes]) {
      if (p === from || p.startsWith(from + "/")) {
        this.nodes.delete(p);
        this.nodes.set(to + p.slice(from.length), n);
      }
    }
    cb(null);
  }

  ftruncate(fd, length, cb) {
    const f = this.fds.get(fd);
    if (!f) return cb(fsError("EBADF"));
    this.truncateNode(f.node, length);
    cb(null);
  }

  truncate(path, length, cb) {
    const node = this.nodes.get(this.resolve(path));
    if (!node) return cb(fsError("ENOENT"));
    this.truncateNode(node, length);
    cb(null);
  }

  truncateNode(node, length) {
    this.grow(node, length);
    if (length > node.size) node.data.fill(0, node.size, length);
    node.size = length;
  }

  fsync(fd, cb) { cb(null); }
  chmod(path, mode, cb) { cb(null); }
  fchmod(fd, mode, cb) { cb(null); }
  chown(path, uid, gid, cb) { cb(null); }
  fchown(fd, uid, gid, cb) { cb(null); }
  lchown(path, uid, gid, cb) { cb(null); }
  utimes(path, atime, mtime, cb) { cb(null); }
  link(path, link, cb) { cb(fsError("EPERM")); }
  symlink(path, link, cb) { cb(fsError("EPERM")); }
  readlink(path, cb) { cb(fsError("EINVAL")); }
}
const memfs = new MemFS();
globalThis.fs = memfs;
globalThis.process = {
  getuid: () => 0, getgid: () => 0, geteuid: () => 0, getegid: () => 0, getgroups: () => [0],
  pid: 1, ppid: 0, umask: () => 0o022,
  cwd: () => memfs.cwd,
  chdir: (dir) => {
    const p = memfs.resolve(dir);
    const node = memfs.nodes.get(p);
    if (!node) throw fsError("ENOENT");
    if (!node.dir) throw fsError("ENOTDIR");
    memfs.cwd = p;
  },
};
globalThis.path = { resolve: (...segs) => memfs.resolve(segs.join("/")) };

// --- Toolchain

const PKG = "/pkg";
const WORK = "/work";

let toolchain = null; // {compile, link: WebAssembly.Module, packages: string[]}

// unpackPackages reads gopkg.bin: a little-endian uint32 header length, a
// JSON header [[importPath, size], ...], then each archive's bytes in order.
function unpackPackages(bytes) {
  const view = new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength);
  const hlen = view.getUint32(0, true);
  const header = JSON.parse(new TextDecoder().decode(bytes.subarray(4, 4 + hlen)));
  let off = 4 + hlen;
  const packages = [];
  for (const [path, size] of header) {
    memfs.writeFile(`${PKG}/${path}.a`, bytes.subarray(off, off + size));
    packages.push(path);
    off += size;
  }
  return packages;
}

function installToolchain(compileBytes, linkBytes, pkgBytes) {
  const packages = unpackPackages(pkgBytes);
  const importcfg = packages.map((p) => `packagefile ${p}=${PKG}/${p}.a`).join("\n") + "\n";
  memfs.writeFile(`${PKG}/importcfg`, new TextEncoder().encode(importcfg));
  return Promise.all([WebAssembly.compile(compileBytes), WebAssembly.compile(linkBytes)]).then(([compile, link]) => {
    toolchain = { compile, link, packages };
    return toolchain;
  });
}

// runWasm runs one Go program to completion and returns its exit code.
// onOutput receives (fd, bytes) for stdout and stderr.
async function runWasm(mod, argv, onOutput) {
  const go = new Go();
  go.argv = argv;
  go.env = { GOOS: "js", GOARCH: "wasm", GOROOT: "/goroot", HOME: "/home", TMPDIR: "/tmp", PWD: memfs.cwd };
  let exitCode = 0;
  go.exit = (code) => { exitCode = code; };
  memfs.onOutput = onOutput;
  const inst = await WebAssembly.instantiate(mod, go.importObject);
  await go.run(inst);
  return exitCode;
}

function collector() {
  const dec = new TextDecoder();
  let text = "";
  return { sink: (fd, bytes) => { text += dec.decode(bytes, { stream: true }); }, text: () => text + dec.decode() };
}

// batcher coalesces program output into messages: the runtime writes a panic
// a few bytes at a time. It flushes by size and age as well as on a timer,
// because a program that never yields (a busy loop that prints) never lets
// the timer run.
function batcher(emit) {
  const dec = { 1: new TextDecoder(), 2: new TextDecoder() };
  let fd = 0;
  let text = "";
  let last = performance.now();
  let timer = null;
  const flush = () => {
    if (timer !== null) clearTimeout(timer);
    timer = null;
    if (text) emit({ type: fd === 2 ? "stderr" : "stdout", text });
    text = "";
    last = performance.now();
  };
  const write = (f, bytes) => {
    if (f !== fd) {
      flush();
      fd = f;
    }
    text += dec[f].decode(bytes, { stream: true });
    if (text.length > 8192 || performance.now() - last > 50) flush();
    else if (timer === null) timer = setTimeout(flush, 16);
  };
  return { write, flush };
}

// compileAndRun builds src and runs it. emit receives the messages listed at
// the top of this file, without id.
async function compileAndRun(src, emit) {
  const tc = toolchain;
  memfs.removeTree(WORK);
  memfs.removeTree("/tmp");
  memfs.mkdirAll("/tmp");
  memfs.mkdirAll("/home");
  memfs.writeFile(`${WORK}/main.go`, new TextEncoder().encode(src));
  // A go.mod gives programs that read a file (like the file examples) something to open.
  memfs.writeFile(`${WORK}/go.mod`, new TextEncoder().encode("module example.com/playground\n\ngo 1.27\n"));
  memfs.cwd = WORK;

  let t0 = performance.now();
  emit({ type: "status", text: "Compiling…", progress: -1 });
  let out = collector();
  let code = await runWasm(tc.compile, [
    "compile", "-o", `${WORK}/main.a`, "-p", "main", "-complete", "-c=1", "-nolocalimports",
    "-trimpath", `${WORK}=>`, "-importcfg", `${PKG}/importcfg`, "-pack", "main.go",
  ], out.sink);
  if (code !== 0) {
    return emit({ type: "done", phase: "compile", exitCode: code, output: out.text(), ms: Math.round(performance.now() - t0) });
  }

  emit({ type: "status", text: "Linking…", progress: -1 });
  out = collector();
  code = await runWasm(tc.link, [
    "link", "-o", `${WORK}/main.wasm`, "-importcfg", `${PKG}/importcfg`, "-buildmode=exe", "-s", "-w", `${WORK}/main.a`,
  ], out.sink);
  if (code !== 0) {
    return emit({ type: "done", phase: "link", exitCode: code, output: out.text(), ms: Math.round(performance.now() - t0) });
  }
  const buildMs = Math.round(performance.now() - t0);

  emit({ type: "status", text: "Running…" });
  const prog = await WebAssembly.compile(memfs.readFile(`${WORK}/main.wasm`));
  memfs.removeTree(`${WORK}/main.a`);
  memfs.removeTree(`${WORK}/main.wasm`);
  t0 = performance.now();
  const out2 = batcher(emit);
  code = await runWasm(prog, ["main"], out2.write);
  out2.flush();
  emit({ type: "done", phase: "run", exitCode: code, buildMs, ms: Math.round(performance.now() - t0) });
}

// --- Worker glue

// fetchGz downloads a gzip file and returns its decompressed bytes. Some
// servers send .gz files with Content-Encoding: gzip, so the browser has
// already decompressed them: check the gzip magic number before inflating.
async function fetchGz(url, onBytes) {
  const resp = await fetch(url);
  if (!resp.ok) throw new Error(`fetch ${url}: HTTP ${resp.status}`);
  const chunks = [];
  const reader = resp.body.getReader();
  for (;;) {
    const { done, value } = await reader.read();
    if (done) break;
    chunks.push(value);
    if (onBytes) onBytes(value.length);
  }
  const blob = new Blob(chunks);
  const head = new Uint8Array(await blob.slice(0, 2).arrayBuffer());
  if (head[0] !== 0x1f || head[1] !== 0x8b) return new Uint8Array(await blob.arrayBuffer());
  return new Uint8Array(await new Response(blob.stream().pipeThrough(new DecompressionStream("gzip"))).arrayBuffer());
}

let ready = null;

function loadToolchain(emit) {
  if (!ready) {
    ready = (async () => {
      const base = new URL(".", self.location.href);
      const files = ["compile.wasm.gz", "link.wasm.gz", "gopkg.bin.gz"];
      const sizes = await (await fetch(new URL("sizes.json", base))).json();
      const total = files.reduce((n, f) => n + (sizes[f] || 0), 0);
      let got = 0;
      const tick = (n) => {
        got += n;
        emit({
          type: "status",
          text: `Downloading the Go compiler (first run only) · ${(got / 1e6).toFixed(1)} / ${(total / 1e6).toFixed(1)} MB`,
          progress: total ? Math.min(got / total, 1) : -1,
        });
      };
      const [c, l, p] = await Promise.all(files.map((f) => fetchGz(new URL(f, base), tick)));
      emit({ type: "status", text: "Preparing the Go compiler…", progress: -1 });
      return installToolchain(c, l, p);
    })();
    ready.catch(() => { ready = null; });
  }
  return ready;
}

if (typeof importScripts === "function") {
  importScripts("wasm_exec.js");
  self.onmessage = async (e) => {
    const { type, id, src } = e.data;
    if (type !== "run") return;
    const emit = (msg) => self.postMessage({ ...msg, id });
    try {
      await loadToolchain(emit);
      await compileAndRun(src, emit);
    } catch (err) {
      emit({ type: "error", message: String((err && err.stack) || err) });
    }
  };
}
