// A minimal Chrome DevTools Protocol client and the page helpers that
// drive Duck-UI.

import { SetupError, sleep } from "./proc.mjs";

// norm folds white space, to compare editor text with what was typed.
export const norm = (s) => (s ?? "").replace(/\s+/g, " ").trim();

// CDP is a minimal Chrome DevTools Protocol client over one browser
// connection with flattened sessions. When the connection closes, every
// open and later send fails at once.
export class CDP {
  constructor(ws) {
    this.ws = ws;
    this.id = 0;
    this.pending = new Map();
    this.handlers = [];
    this.closed = null;
    const lost = () => {
      if (this.closed) return;
      this.closed = new Error("Chrome connection closed");
      for (const p of this.pending.values()) p.reject(new Error(`${p.method}: ${this.closed.message}`));
      this.pending.clear();
    };
    ws.onclose = lost;
    ws.onerror = lost;
    ws.onmessage = (m) => {
      const d = JSON.parse(m.data);
      if (d.id !== undefined) {
        const p = this.pending.get(d.id);
        if (!p) return;
        this.pending.delete(d.id);
        if (d.error) p.reject(new Error(`${p.method}: ${d.error.message}`));
        else p.resolve(d.result);
        return;
      }
      for (const h of this.handlers) h(d.method, d.params, d.sessionId);
    };
  }

  static async connect(url) {
    const ws = new WebSocket(url);
    await new Promise((ok, fail) => {
      ws.onopen = ok;
      ws.onerror = () => fail(new SetupError(`cannot connect to ${url}`));
    });
    return new CDP(ws);
  }

  on(h) {
    this.handlers.push(h);
  }

  send(method, params = {}, sessionId, timeout = 30_000) {
    if (this.closed) return Promise.reject(new Error(`${method}: ${this.closed.message}`));
    const id = ++this.id;
    this.ws.send(JSON.stringify({ id, method, params, sessionId }));
    return new Promise((resolve, reject) => {
      this.pending.set(id, { resolve, reject, method });
      setTimeout(() => {
        if (this.pending.delete(id)) reject(new Error(`${method}: no answer in ${timeout} ms`));
      }, timeout);
    });
  }

  close() {
    this.ws.close();
  }
}

// newPage opens url in a new tab and returns its session id. pages maps
// targetId -> sessionId; the caller's Target.attachedToTarget handler
// fills it. browserContextId, when given, opens the tab in that browser
// context instead of the default one.
export async function newPage(cdp, pages, url, browserContextId) {
  const { targetId } = await cdp.send("Target.createTarget", { url, browserContextId });
  for (const deadline = Date.now() + 10_000; Date.now() < deadline; await sleep(50)) {
    if (pages.has(targetId)) return pages.get(targetId);
  }
  throw new SetupError("new tab did not attach");
}

// Page drives Duck-UI through one page session. waitFor looks for an
// element every `every` ms; with trace, center also tells what is at the
// point it found.
export class Page {
  constructor(cdp, sid, { every = 250, trace = false } = {}) {
    this.cdp = cdp;
    this.sid = sid;
    this.every = every;
    this.trace = trace;
  }

  // eval returns the value of expr in the page; undefined when it throws.
  async eval(expr, timeout = 30_000) {
    const r = await this.cdp.send(
      "Runtime.evaluate",
      { expression: expr, awaitPromise: true, returnByValue: true },
      this.sid,
      timeout,
    );
    return r?.result?.value;
  }

  // center returns [x, y] for the middle of the last element matching pred,
  // or null. With trace it returns [x, y, what], what describing the element
  // at that point; it is read in the same evaluate, so the click follows
  // right after.
  center(pred, sel = "button, a, [role=button], .cm-content, input") {
    const what = this.trace
      ? `const at = document.elementFromPoint(x, y);
      return [x, y, at ? at.tagName.toLowerCase() + " " + (at.textContent || "").trim().slice(0, 60) : "nothing"];`
      : "return [x, y];";
    return this.eval(`(() => {
      const el = [...document.querySelectorAll(${JSON.stringify(sel)})].findLast((e) => ${pred});
      if (!el) return null;
      el.scrollIntoView({ block: "center" });
      const b = el.getBoundingClientRect();
      const x = b.x + b.width / 2, y = b.y + b.height / 2;
      ${what}
    })()`);
  }

  async waitFor(what, pred, timeout, every = this.every) {
    for (const deadline = Date.now() + timeout; Date.now() < deadline; await sleep(every)) {
      const r = await this.center(pred);
      if (r) return r;
    }
    throw new Error(`UI: no ${what} after ${timeout / 1000} s`);
  }

  async click(at) {
    for (const type of ["mousePressed", "mouseReleased"]) {
      await this.cdp.send(
        "Input.dispatchMouseEvent",
        { type, x: at[0], y: at[1], button: "left", clickCount: 1 },
        this.sid,
      );
    }
  }

  type(text) {
    return this.cdp.send("Input.insertText", { text }, this.sid);
  }

  // editorText is the text of the last CodeMirror editor on the page.
  editorText() {
    return this.eval(`[...document.querySelectorAll(".cm-content")].at(-1)?.innerText ?? ""`);
  }

  // clearEditor selects everything in the focused editor and deletes it.
  async clearEditor() {
    const keys = [
      { key: "a", code: "KeyA", windowsVirtualKeyCode: 65, commands: ["selectAll"] },
      { key: "Backspace", code: "Backspace", windowsVirtualKeyCode: 8, commands: ["deleteBackward"] },
    ];
    for (const k of keys) {
      await this.cdp.send("Input.dispatchKeyEvent", { type: "rawKeyDown", ...k }, this.sid);
      await this.cdp.send("Input.dispatchKeyEvent", { type: "keyUp", key: k.key, code: k.code, windowsVirtualKeyCode: k.windowsVirtualKeyCode }, this.sid);
    }
  }
}
