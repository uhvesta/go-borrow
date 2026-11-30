// go-borrow playground: runs the checker compiled to WebAssembly in the page.
// Loaded on every page via extra_javascript; mounts only where #gb-playground
// exists, and re-mounts after Material's instant navigation.
//
// Every CodeMirror import pins the same exact dependency versions (`?deps=`).
// Without that, esm.sh resolves each package's semver ranges to different
// URLs, the browser loads duplicate copies of @codemirror/language and
// @lezer/highlight, and Go syntax highlighting silently never applies.
import { EditorView, basicSetup } from "https://esm.sh/codemirror@6.0.2?deps=@codemirror/autocomplete@6.20.4,@codemirror/commands@6.11.2,@codemirror/language@6.13.1,@codemirror/lint@6.9.8,@codemirror/search@6.7.3,@codemirror/state@6.7.6,@codemirror/view@6.44.2,@lezer/common@1.5.7,@lezer/highlight@1.2.5,@lezer/lr@1.4.13,@lezer/go@1.0.1,@codemirror/streamparser@6.0.0,style-mod@4.1.5,crelt@1.0.7,w3c-keyname@2.2.8,@marijn/find-cluster-break@1.0.4";
import { EditorState, Compartment } from "https://esm.sh/@codemirror/state@6.7.6?deps=@marijn/find-cluster-break@1.0.4";
import { keymap } from "https://esm.sh/@codemirror/view@6.44.2?deps=@codemirror/state@6.7.6,style-mod@4.1.5,crelt@1.0.7,w3c-keyname@2.2.8,@marijn/find-cluster-break@1.0.4";
import { indentWithTab } from "https://esm.sh/@codemirror/commands@6.11.2?deps=@codemirror/language@6.13.1,@codemirror/state@6.7.6,@codemirror/view@6.44.2,@lezer/common@1.5.7,@lezer/highlight@1.2.5,@lezer/lr@1.4.13,@codemirror/streamparser@6.0.0,style-mod@4.1.5,crelt@1.0.7,w3c-keyname@2.2.8,@marijn/find-cluster-break@1.0.4";
import { indentUnit } from "https://esm.sh/@codemirror/language@6.13.1?deps=@codemirror/state@6.7.6,@codemirror/view@6.44.2,@lezer/common@1.5.7,@lezer/highlight@1.2.5,@lezer/lr@1.4.13,@codemirror/streamparser@6.0.0,style-mod@4.1.5,crelt@1.0.7,w3c-keyname@2.2.8,@marijn/find-cluster-break@1.0.4";
import { go } from "https://esm.sh/@codemirror/lang-go@6.0.1?deps=@codemirror/autocomplete@6.20.4,@codemirror/language@6.13.1,@codemirror/state@6.7.6,@codemirror/view@6.44.2,@lezer/common@1.5.7,@lezer/highlight@1.2.5,@lezer/lr@1.4.13,@lezer/go@1.0.1,@codemirror/streamparser@6.0.0,style-mod@4.1.5,crelt@1.0.7,w3c-keyname@2.2.8,@marijn/find-cluster-break@1.0.4";
import { linter, lintGutter, setDiagnostics } from "https://esm.sh/@codemirror/lint@6.9.8?deps=@codemirror/state@6.7.6,@codemirror/view@6.44.2,style-mod@4.1.5,crelt@1.0.7,w3c-keyname@2.2.8,@marijn/find-cluster-break@1.0.4";
import { oneDark } from "https://esm.sh/@codemirror/theme-one-dark@6.1.3?deps=@codemirror/language@6.13.1,@codemirror/state@6.7.6,@codemirror/view@6.44.2,@lezer/common@1.5.7,@lezer/highlight@1.2.5,@lezer/lr@1.4.13,@codemirror/streamparser@6.0.0,style-mod@4.1.5,crelt@1.0.7,w3c-keyname@2.2.8,@marijn/find-cluster-break@1.0.4";

const asset = (name) => new URL(name, import.meta.url).href;

const BLANK = `package main

import (
	"fmt"

	"github.com/uhvesta/go-borrow/own"
)

func main() {
	x := own.New(42)
	fmt.Println(x.Get())
}
`;

const EXAMPLES = [
  { file: "tour.go", title: "Tour: three bugs Go accepts", strict: true },
  { file: "use_after_move.go", title: "E001 · Use after move" },
  { file: "double_close.go", title: "E002 · Double close" },
  { file: "borrow_conflict.go", title: "E003 · Borrow conflict" },
  { file: "mutate_while_borrowed.go", title: "E004 · Mutate while borrowed" },
  { file: "dangling.go", title: "E007 · Dangling borrow" },
  { file: "file_leak.go", title: "E008 · Unclosed file", strict: true },
  { file: "goroutine.go", title: "E009 · Borrow escapes into goroutine" },
  { file: "mutex.go", title: "Clean: own.Mutex counter" },
  { src: BLANK, title: "Blank file" },
];

// The checker loads once per page session and survives instant navigation.
let checkerPromise = null;

function loadScript(src) {
  return new Promise((resolve, reject) => {
    const s = document.createElement("script");
    s.src = src;
    s.onload = resolve;
    s.onerror = () => reject(new Error(`failed to load ${src}`));
    document.head.appendChild(s);
  });
}

// Byte sizes of the downloads, written by scripts/build-playground.sh. The
// Content-Length header can't be used for progress: GitHub Pages gzips .wasm
// files in transit, so it gives the compressed size.
let sizesPromise = null;
function loadSizes() {
  if (!sizesPromise) {
    sizesPromise = fetch(asset("sizes.json"))
      .then((r) => (r.ok ? r.json() : {}))
      .catch(() => ({}));
  }
  return sizesPromise;
}

async function fetchBytes(url, onProgress) {
  const resp = await fetch(url);
  if (!resp.ok) throw new Error(`${url}: HTTP ${resp.status}`);
  if (!resp.body) return new Uint8Array(await resp.arrayBuffer());
  const reader = resp.body.getReader();
  const chunks = [];
  let got = 0;
  for (;;) {
    const { done, value } = await reader.read();
    if (done) break;
    chunks.push(value);
    got += value.length;
    onProgress(got);
  }
  const out = new Uint8Array(got);
  let off = 0;
  for (const c of chunks) {
    out.set(c, off);
    off += c.length;
  }
  return out;
}

function loadChecker(onStatus) {
  if (checkerPromise) return checkerPromise;
  checkerPromise = (async () => {
    if (!globalThis.Go) await loadScript(asset("wasm_exec.js"));
    const sizes = await loadSizes();
    const total = (sizes["go-borrow.wasm"] || 0) + (sizes["exports.zip"] || 0);
    const got = { wasm: 0, exports: 0 };
    const report = () => {
      const n = got.wasm + got.exports;
      const mb = total
        ? `${(n / 1e6).toFixed(1)} / ${(total / 1e6).toFixed(1)} MB`
        : `${(n / 1e6).toFixed(1)} MB`;
      onStatus(`Downloading the borrow checker (WebAssembly) · ${mb}`, total ? Math.min(n / total, 1) : -1);
    };
    report();
    const [wasm, bundle] = await Promise.all([
      fetchBytes(asset("go-borrow.wasm"), (n) => { got.wasm = n; report(); }),
      fetchBytes(asset("exports.zip"), (n) => { got.exports = n; report(); }),
    ]);
    onStatus("Starting the borrow checker…", -1);
    // Let the status paint before instantiating blocks the main thread.
    await new Promise((r) => requestAnimationFrame(() => setTimeout(r, 0)));
    const goRuntime = new globalThis.Go();
    const { instance } = await WebAssembly.instantiate(wasm, goRuntime.importObject);
    goRuntime.run(instance).then(() => {
      checkerPromise = null;
    });
    const packages = globalThis.goBorrow.init(bundle);
    return { api: globalThis.goBorrow, packages };
  })();
  checkerPromise.catch(() => { checkerPromise = null; });
  return checkerPromise;
}

// The runner compiles and runs programs with the real Go toolchain in a Web
// Worker (gorun.js). The worker downloads the toolchain on the first Run and
// keeps it; stopping a program terminates the worker, so the next Run starts a
// new one (the toolchain then comes from the HTTP cache).
const MAX_OUTPUT = 1 << 20; // characters of program output kept before stopping

const runner = {
  worker: null,
  nextId: 1,
  handlers: new Map(), // run id -> onMessage

  start(src, onMessage) {
    if (!this.worker) {
      this.worker = new Worker(asset("gorun.js"));
      this.worker.onmessage = (e) => {
        const h = this.handlers.get(e.data.id);
        if (h) h(e.data);
      };
      this.worker.onerror = (e) => {
        for (const h of this.handlers.values()) h({ type: "error", message: e.message || "the runner failed to start" });
        this.kill();
      };
    }
    const id = this.nextId++;
    this.handlers.set(id, (msg) => {
      if (msg.type === "done" || msg.type === "error") this.handlers.delete(id);
      onMessage(msg);
    });
    this.worker.postMessage({ type: "run", id, src });
    return id;
  },

  kill() {
    if (this.worker) this.worker.terminate();
    this.worker = null;
    this.handlers.clear();
  },
};

function lineColToPos(doc, line, col) {
  if (!line) return 0;
  const l = doc.line(Math.min(Math.max(line, 1), doc.lines));
  return Math.min(l.from + Math.max(col - 1, 0), l.to);
}

// Highlight the token starting at pos so markers are visible, not zero-width.
function tokenEnd(doc, pos) {
  const line = doc.lineAt(pos);
  const rest = line.text.slice(pos - line.from);
  const m = rest.match(/^[\w.$]+(\([^)]*\))?/);
  return m && m[0].length ? pos + m[0].length : Math.min(pos + 1, line.to);
}

function isDark() {
  return document.body.getAttribute("data-md-color-scheme") === "slate";
}

function encodeShare(src) {
  return btoa(String.fromCharCode(...new TextEncoder().encode(src)));
}

function decodeShare(s) {
  try {
    return new TextDecoder().decode(Uint8Array.from(atob(s), (c) => c.charCodeAt(0)));
  } catch {
    return null;
  }
}

function mount(root) {
  if (root.dataset.mounted) return;
  root.dataset.mounted = "1";

  root.innerHTML = `
    <div class="gb-toolbar">
      <label class="gb-field">Example
        <select class="gb-example">${EXAMPLES.map((e, i) => `<option value="${i}">${e.title}</option>`).join("")}</select>
      </label>
      <label class="gb-field gb-check"><input type="checkbox" class="gb-strict" checked> Strict drops (E008)</label>
      <span class="gb-spacer"></span>
      <button type="button" class="md-button gb-clear" title="Replace the code with an empty program">Clear</button>
      <button type="button" class="md-button gb-share" title="Copy a link to this code">Share</button>
      <button type="button" class="md-button gb-checkbtn" disabled title="Ctrl/Cmd+Enter">Check</button>
      <button type="button" class="md-button md-button--primary gb-runbtn" title="Shift+Ctrl/Cmd+Enter">Run</button>
    </div>
    <div class="gb-editor"></div>
    <div class="gb-status">Loading…</div>
    <div class="gb-progress" hidden><div class="gb-progress-fill"></div></div>
    <pre class="gb-output"></pre>
    <div class="gb-run" hidden>
      <div class="gb-run-head"><span class="gb-run-title">Program output</span><span class="gb-run-status"></span></div>
      <div class="gb-progress" hidden><div class="gb-progress-fill"></div></div>
      <pre class="gb-run-output"></pre>
    </div>
    <p class="gb-packages"></p>`;

  const $ = (sel) => root.querySelector(sel);
  // progress: a fraction 0..1 fills the bar, -1 animates it (no known end),
  // anything else hides it.
  const setProgress = (bar, progress) => {
    const known = typeof progress === "number";
    bar.hidden = !known;
    bar.classList.toggle("gb-progress--busy", progress === -1);
    if (known && progress >= 0) bar.firstElementChild.style.width = `${(progress * 100).toFixed(1)}%`;
  };
  const status = (msg, kind = "", progress) => {
    $(".gb-status").textContent = msg;
    $(".gb-status").dataset.kind = kind;
    setProgress(root.querySelector(":scope > .gb-progress"), progress);
  };
  const output = $(".gb-output");

  let checker = null;
  let lastResult = null;

  const runCheck = (view) => {
    if (!checker) return [];
    const t0 = performance.now();
    const res = JSON.parse(checker.api.check(view.state.doc.toString(), { strictDrops: $(".gb-strict").checked }));
    const ms = Math.round(performance.now() - t0);
    lastResult = res;
    if (res.internalError) {
      status("The checker crashed on this input. This is a go-borrow bug.", "error");
      output.textContent = res.internalError;
      return [];
    }
    const compile = res.compileErrors || [];
    const diags = res.diagnostics || [];
    if (compile.length) {
      status(`Doesn't compile (${compile.length} error${compile.length > 1 ? "s" : ""}). Borrow checking skipped.`, "error");
    } else if (diags.length) {
      const errs = diags.filter((d) => d.severity === "error").length;
      status(`${diags.length} finding${diags.length > 1 ? "s" : ""} (${errs} error${errs === 1 ? "" : "s"}) · ${ms} ms`, "error");
    } else {
      status(`No borrow errors · ${ms} ms`, "ok");
    }
    output.textContent = res.output || "";
    const doc = view.state.doc;
    return [...compile, ...diags].map((d) => {
      const from = lineColToPos(doc, d.line, d.column);
      const notes = (d.notes || []).map((n) => `\n  note${n.line ? ` (line ${n.line})` : ""}: ${n.message}`).join("");
      return {
        from,
        to: tokenEnd(doc, from),
        severity: d.severity === "warning" ? "warning" : "error",
        source: d.code || "compile",
        message: d.message + notes,
      };
    });
  };

  // Check now and show the result. (forceLinting can't do this: it only runs
  // when an edit left a lint pending, so it does nothing right after the
  // checker loads or when Check is clicked on unchanged code.)
  const checkNow = (v) => {
    v.dispatch(setDiagnostics(v.state, runCheck(v)));
  };

  const themeSlot = new Compartment();
  const view = new EditorView({
    parent: $(".gb-editor"),
    state: EditorState.create({
      doc: "",
      extensions: [
        basicSetup,
        go(),
        EditorState.tabSize.of(4),
        indentUnit.of("\t"),
        themeSlot.of(isDark() ? oneDark : []),
        lintGutter(),
        linter(runCheck, { delay: 400 }),
        // Tab indents (Go uses hard tabs). Press Esc, then Tab, to move focus out of the editor.
        keymap.of([
          { key: "Mod-Enter", run: (v) => { checkNow(v); return true; } },
          { key: "Shift-Mod-Enter", run: () => { toggleRun(); return true; } },
          indentWithTab,
        ]),
      ],
    }),
  });

  const themeObserver = new MutationObserver(() => {
    view.dispatch({ effects: themeSlot.reconfigure(isDark() ? oneDark : []) });
  });
  themeObserver.observe(document.body, { attributes: true, attributeFilter: ["data-md-color-scheme"] });

  // Running.
  const runPanel = $(".gb-run");
  const runOut = $(".gb-run-output");
  const runStatus = (msg, kind = "", progress) => {
    $(".gb-run-status").textContent = msg;
    $(".gb-run-status").dataset.kind = kind;
    setProgress(runPanel.querySelector(".gb-progress"), progress);
  };
  let running = null; // {id, chars} while a program builds or runs

  const setRunning = (r) => {
    running = r;
    $(".gb-runbtn").textContent = r ? "Stop" : "Run";
    $(".gb-runbtn").title = r ? "Stop the program" : "Shift+Ctrl/Cmd+Enter";
  };

  const appendOutput = (text, stream) => {
    if (!running) return;
    if (running.chars + text.length > MAX_OUTPUT) {
      text = text.slice(0, Math.max(0, MAX_OUTPUT - running.chars));
      stopRun("Stopped: the program printed more than 1 MB of output.");
    }
    if (running) running.chars += text.length;
    const atBottom = runOut.scrollHeight - runOut.scrollTop - runOut.clientHeight < 8;
    if (stream === "stderr") {
      const span = document.createElement("span");
      span.className = "gb-stderr";
      span.textContent = text;
      runOut.appendChild(span);
    } else {
      runOut.appendChild(document.createTextNode(text));
    }
    if (atBottom) runOut.scrollTop = runOut.scrollHeight;
  };

  const stopRun = (msg = "Stopped.") => {
    runner.kill();
    setRunning(null);
    runStatus(msg, "error");
  };

  const secs = (ms) => (ms < 1000 ? `${ms} ms` : `${(ms / 1000).toFixed(1)} s`);

  const toggleRun = () => {
    if (running) return stopRun();
    if (lastResult && (lastResult.compileErrors || []).length) {
      runPanel.hidden = false;
      runOut.textContent = "";
      runStatus("Fix the compile errors above first.", "error");
      return;
    }
    runPanel.hidden = false;
    runOut.textContent = "";
    runStatus("Starting…", "", -1);
    const id = runner.start(view.state.doc.toString(), (msg) => {
      if (!running || running.id !== id) return;
      switch (msg.type) {
        case "status":
          runStatus(msg.text, "", msg.progress);
          break;
        case "stdout":
        case "stderr":
          appendOutput(msg.text, msg.type);
          break;
        case "done":
          setRunning(null);
          if (msg.phase !== "run") {
            runOut.textContent = msg.output || "";
            runStatus(msg.phase === "compile" ? "Doesn't compile." : "Link failed.", "error");
          } else if (msg.exitCode === 0) {
            runStatus(`Exited · built in ${secs(msg.buildMs)}, ran in ${secs(msg.ms)}`, "ok");
          } else {
            runStatus(`Exited with status ${msg.exitCode} · ran in ${secs(msg.ms)}`, "error");
          }
          if (!runOut.textContent) runOut.textContent = msg.phase === "run" ? "(no output)" : "";
          break;
        case "error":
          setRunning(null);
          runStatus("The runner failed.", "error");
          runOut.textContent = msg.message;
          break;
      }
    });
    setRunning({ id, chars: 0 });
  };

  const setDoc = (text) => {
    view.dispatch({ changes: { from: 0, to: view.state.doc.length, insert: text } });
  };

  const loadExample = async (i) => {
    const ex = EXAMPLES[i];
    $(".gb-example").value = String(i);
    $(".gb-strict").checked = ex.strict !== false;
    if (ex.src !== undefined) {
      setDoc(ex.src);
      return;
    }
    const resp = await fetch(asset(`_examples/${ex.file}`));
    setDoc(resp.ok ? await resp.text() : `// failed to load ${ex.file}: HTTP ${resp.status}\n`);
  };

  $(".gb-example").addEventListener("change", (e) => {
    history.replaceState(null, "", location.pathname);
    loadExample(Number(e.target.value));
  });
  $(".gb-clear").addEventListener("click", () => {
    history.replaceState(null, "", location.pathname);
    loadExample(EXAMPLES.findIndex((e) => e.src === BLANK));
    view.focus();
  });
  $(".gb-strict").addEventListener("change", () => checkNow(view));
  $(".gb-checkbtn").addEventListener("click", () => checkNow(view));
  $(".gb-runbtn").addEventListener("click", () => toggleRun());
  $(".gb-share").addEventListener("click", async () => {
    const strict = $(".gb-strict").checked ? "&strict=1" : "&strict=0";
    const url = `${location.origin}${location.pathname}#code=${encodeShare(view.state.doc.toString())}${strict}`;
    history.replaceState(null, "", url);
    try {
      await navigator.clipboard.writeText(url);
      $(".gb-share").textContent = "Link copied";
    } catch {
      $(".gb-share").textContent = "Link in address bar";
    }
    setTimeout(() => { $(".gb-share").textContent = "Share"; }, 2000);
  });

  const params = new URLSearchParams(location.hash.slice(1));
  const shared = params.get("code") && decodeShare(params.get("code"));
  if (shared) {
    $(".gb-strict").checked = params.has("strict") ? params.get("strict") === "1" : true;
    setDoc(shared);
  } else {
    loadExample(0);
  }

  loadChecker((msg, progress) => status(msg, "", progress))
    .then((c) => {
      checker = c;
      status("Checking…", "", -1);
      $(".gb-checkbtn").disabled = false;
      $(".gb-packages").innerHTML =
        "Importable packages: " + c.packages.map((p) => `<code>${p}</code>`).join(", ");
      // Let "Checking…" paint; the first check can take a moment.
      requestAnimationFrame(() => setTimeout(() => checkNow(view), 0));
    })
    .catch((err) => {
      status(`Couldn't load the checker: ${err.message}`, "error");
    });
}

function init() {
  const root = document.getElementById("gb-playground");
  if (root) mount(root);
}

if (globalThis.document$) {
  globalThis.document$.subscribe(init);
} else {
  init();
}
