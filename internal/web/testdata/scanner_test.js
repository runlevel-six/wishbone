// Runs static/barcode.js in Node against a pretend page. See
// TestBarcodeScannerScript. No dependencies, and no network: the only fetches
// it could make go through the stubs below, which record them.
"use strict";
const assert = require("node:assert");
const fs = require("node:fs");
const path = require("node:path");
const vm = require("node:vm");

const STATIC = path.join(__dirname, "..", "static");
const SOURCE = fs.readFileSync(path.join(STATIC, "barcode.js"), "utf8");
const settle = () => new Promise((r) => setTimeout(r, 5));

class Element {
  constructor() { this.on = {}; this.attrs = {}; this.hidden = true; this.textContent = ""; this.value = ""; }
  addEventListener(name, fn) { (this.on[name] ||= []).push(fn); }
  fire(name, ev) { (this.on[name] || []).forEach((fn) => fn(ev || {})); }
  getAttribute(name) { return this.attrs[name]; }
}

function deferred() {
  const d = {};
  d.promise = new Promise((resolve, reject) => { d.resolve = resolve; d.reject = reject; });
  return d;
}

function camera() {
  const track = new Element();
  track.live = true;
  track.stop = () => { track.live = false; };
  return { track, getTracks: () => [track] };
}

// page builds a document around the script and runs it.
function page(opts = {}) {
  const el = {};
  for (const id of ["scan", "form", "dialog", "video", "status", "message", "cancel"]) { el["barcode-" + id] = new Element(); }
  const p = { scripts: [], submitted: [], results: [], frames: 0, el };
  p.scan = el["barcode-scan"];
  p.dialog = el["barcode-dialog"];
  p.message = el["barcode-message"];
  p.scan.attrs = { "data-decoder-src": "/static/zxing_reader.js?v=1", "data-decoder-wasm": "/static/zxing_reader.wasm?v=1" };
  p.digits = new Element();
  p.format = new Element();
  el["barcode-form"].elements = { namedItem: (n) => ({ barcode: p.digits, format: p.format })[n] };
  p.dialog.open = false;
  p.dialog.showModal = () => { p.dialog.open = true; };
  p.dialog.close = () => { p.dialog.open = false; setTimeout(() => p.dialog.fire("close")); };
  Object.assign(el["barcode-video"], { readyState: 4, videoWidth: 640, videoHeight: 480, pause() {}, play: () => Promise.resolve() });

  p.decoder = deferred();
  const reader = {
    prepareZXingModule: (o) => { p.wasm = o.overrides.locateFile("zxing_reader.wasm", ""); return p.decoder.promise; },
    readBarcodes: async () => { p.frames++; if (p.results instanceof Error) { throw p.results; } return p.results; },
  };
  const document = new Element();
  Object.assign(document, {
    visibilityState: "visible",
    getElementById: (id) => el[id] || null,
    createElement: (tag) => tag === "canvas"
      ? { getContext: () => ({ drawImage() {}, getImageData: () => ({}) }) }
      : new Element(),
    head: { appendChild: (s) => { p.scripts.push(s.src); setTimeout(() => { if (opts.noScript) { s.onerror(new Error("offline")); } else { p.window.ZXingWASM = reader; s.onload(); } }); } },
  });
  p.document = document;
  p.window = new Element();
  Object.assign(p.window, {
    isSecureContext: !opts.insecure,
    htmx: { trigger: (f, name) => p.submitted.push([name, p.digits.value, p.format.value]) },
  });
  p.permission = deferred();
  const navigator = opts.noMedia ? {} : { mediaDevices: { getUserMedia: (c) => { p.constraints = c; return p.permission.promise; } } };
  const none = () => { throw new Error("barcode.js tried to use the network"); };
  vm.runInNewContext(SOURCE, {
    window: p.window, document, navigator, setTimeout, clearTimeout, WebAssembly, Promise, Error,
    console: { warn() {} }, fetch: none, XMLHttpRequest: none,
  });
  return p;
}

// scanning gets a page to the point where frames are being read.
async function scanning(opts) {
  const p = page(opts);
  p.scan.fire("click");
  p.stream = camera();
  p.permission.resolve(p.stream);
  p.decoder.resolve();
  await settle();
  assert.ok(p.stream.track.live, "the camera should be on");
  assert.ok(p.frames > 0, "no frame was read");
  return p;
}

function off(p) {
  assert.ok(!p.stream.track.live, "the camera was left on");
  assert.ok(!p.dialog.open, "the dialog was left open");
  assert.strictEqual(p.el["barcode-video"].srcObject, null);
}

const tests = {
  "nothing loads until a scan starts, and then only from /static/": async () => {
    const p = page();
    await settle();
    assert.deepStrictEqual(p.scripts, []);
    p.scan.fire("click");
    await settle();
    assert.deepStrictEqual(p.scripts, ["/static/zxing_reader.js?v=1"]);
    assert.strictEqual(p.wasm, "/static/zxing_reader.wasm?v=1");
    assert.strictEqual(p.constraints.video.facingMode.ideal, "environment");
    assert.strictEqual(p.constraints.audio, false);
  },
  "a barcode turns the camera off and submits the number with its format": async () => {
    const p = await scanning();
    p.results = [{ isValid: true, format: "UPCE", text: "0042100005264" }];
    await new Promise((r) => setTimeout(r, 200));
    off(p);
    assert.deepStrictEqual(p.submitted, [["submit", "0042100005264", "upce"]]);
    p.digits.fire("input");
    assert.strictEqual(p.format.value, "", "an edited number kept the scanned format");
  },
  "cancel": async () => { const p = await scanning(); p.el["barcode-cancel"].fire("click"); off(p); },
  "escape": async () => { const p = await scanning(); p.dialog.fire("cancel"); off(p); },
  "dialog closed some other way": async () => { const p = await scanning(); p.dialog.close(); await settle(); off(p); },
  "page hide": async () => { const p = await scanning(); p.window.fire("pagehide"); off(p); },
  "app sent to the background": async () => {
    const p = await scanning();
    p.document.visibilityState = "hidden";
    p.document.fire("visibilitychange");
    off(p);
  },
  "camera taken away": async () => {
    const p = await scanning();
    p.stream.track.fire("ended");
    off(p);
    assert.match(p.message.textContent, /stopped working.*type the digits/);
  },
  "decoder error": async () => {
    const p = await scanning();
    p.results = new Error("boom");
    await new Promise((r) => setTimeout(r, 200));
    off(p);
    assert.match(p.message.textContent, /type the digits/);
  },
  "cancelled while the permission prompt is up": async () => {
    const p = page();
    p.scan.fire("click");
    p.el["barcode-cancel"].fire("click");
    p.stream = camera();
    p.permission.resolve(p.stream);
    p.decoder.resolve();
    await settle();
    assert.ok(!p.stream.track.live, "the camera came on after cancel");
    assert.strictEqual(p.frames, 0);
    assert.ok(p.message.hidden, "cancelling is not a failure");
  },
  "cancelled while the decoder is loading": async () => {
    const p = page();
    p.scan.fire("click");
    p.stream = camera();
    p.permission.resolve(p.stream);
    await settle();
    p.dialog.fire("cancel");
    off(p);
    p.decoder.resolve();
    await settle();
    assert.strictEqual(p.frames, 0);
  },
  "decoder that will not load, with the prompt still up": async () => {
    const p = page({ noScript: true });
    p.scan.fire("click");
    await settle();
    assert.match(p.message.textContent, /could not be loaded.*type the digits/);
    p.stream = camera();
    p.permission.resolve(p.stream);
    await settle();
    assert.ok(!p.stream.track.live);
  },
  "permission denied, no camera, busy": async () => {
    for (const [name, want] of [["NotAllowedError", /not allowed/], ["NotFoundError", /No camera/], ["NotReadableError", /could not be started/]]) {
      const p = page();
      p.scan.fire("click");
      p.permission.reject(Object.assign(new Error(name), { name }));
      await settle();
      assert.match(p.message.textContent, want);
      assert.match(p.message.textContent, /type the digits/);
      assert.ok(!p.message.hidden && !p.dialog.open);
    }
  },
  "not https, or no camera support": async () => {
    for (const [opts, want] of [[{ insecure: true }, /https/], [{ noMedia: true }, /cannot use a camera/]]) {
      const p = page(opts);
      p.scan.fire("click");
      await settle();
      assert.match(p.message.textContent, want);
      assert.deepStrictEqual(p.scripts, []);
      assert.ok(!p.dialog.open);
    }
  },
  "the vendored decoder reads all four formats": async () => {
    globalThis.ImageData = class { constructor(data, width, height) { Object.assign(this, { data, width, height }); } };
    vm.runInThisContext(fs.readFileSync(path.join(STATIC, "zxing_reader.js"), "utf8") + ";globalThis.ZXingWASM = ZXingWASM;");
    await ZXingWASM.prepareZXingModule({
      overrides: { wasmBinary: fs.readFileSync(path.join(STATIC, "zxing_reader.wasm")) }, fireImmediately: true,
    });
    const L = ["0001101", "0011001", "0010011", "0111101", "0100011", "0110001", "0101111", "0111011", "0110111", "0001011"];
    const flip = (s) => s.replace(/./g, (b) => (b === "0" ? "1" : "0"));
    const code = { L: (d) => L[d], R: (d) => flip(L[d]), G: (d) => [...flip(L[d])].reverse().join("") };
    const set = (digits, sides) => [...digits].map((d, i) => code[sides[i]](d)).join("");
    const ean13 = (sides, s) => "101" + set(s.slice(1, 7), sides) + "01010" + set(s.slice(7), "RRRRRR") + "101";
    for (const [bars, format, text] of [
      [ean13("LGLLGG", "4006381333931"), "EAN13", "4006381333931"],
      [ean13("LLLLLL", "0036000291452"), "EAN13", "0036000291452"], // a UPC-A
      ["101" + set("9638", "LLLL") + "01010" + set("5074", "RRRR") + "101", "EAN8", "96385074"],
      ["101" + set("425261", "GLGGLL") + "010101", "UPCE", "0042100005264"], // 04252614
    ]) {
      const scale = 3, quiet = 12, height = 90;
      const width = (bars.length + 2 * quiet) * scale;
      const data = new Uint8ClampedArray(width * height * 4).fill(255);
      for (let y = 10; y < 80; y++) {
        for (let x = 0; x < bars.length * scale; x++) {
          if (bars[Math.floor(x / scale)] === "1") { data.fill(0, (y * width + x + quiet * scale) * 4, (y * width + x + quiet * scale) * 4 + 3); }
        }
      }
      const got = await ZXingWASM.readBarcodes(new ImageData(data, width, height),
        { formats: ["EAN13", "EAN8", "UPCA", "UPCE"], tryHarder: true, maxNumberOfSymbols: 1 });
      assert.deepStrictEqual(got.map((r) => [r.format, r.text, r.isValid]), [[format, text, true]]);
    }
  },
};

(async () => {
  for (const [name, fn] of Object.entries(tests)) {
    try { await fn(); } catch (err) { console.error("FAIL " + name + "\n", err); process.exitCode = 1; continue; }
    console.log("ok   " + name);
  }
  process.exit();
})();
