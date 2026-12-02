"use strict";

const assert = require("node:assert/strict");
const { readFileSync } = require("node:fs");
const path = require("node:path");
const { test } = require("node:test");
const { Script } = require("node:vm");

const app = new Script(readFileSync(path.join(__dirname, "../static/app.js"), "utf8"));
const dismissKey = "diag-smtp-unconfigured";
const storageKey = "magnetico-dismiss-" + dismissKey;

function storage() {
  const values = new Map();
  return {
    getItem: (key) => values.get(key) ?? null,
    setItem: (key, value) => values.set(key, value),
  };
}

// Each load gets a fresh document. Pass the same storage to simulate a reload.
function loadPage({ key = null, dismissible = true, localStorage }) {
  const callout = { hidden: false, getAttribute: (name) => name === "data-dismiss-key" ? key : null };
  let onDismiss;
  const button = dismissible ? {
    hidden: true,
    closest: (selector) => selector === ".callout" ? callout : null,
    addEventListener(event, handler) {
      if (event === "click") onDismiss = handler;
    },
  } : null;
  let focused = false;
  const main = { focus() { focused = true; } };
  const document = {
    readyState: "complete",
    documentElement: { getAttribute: () => null },
    querySelector: (selector) => selector === "#main" ? main : null,
    querySelectorAll: (selector) => selector === "[data-dismiss]" && button ? [button] : [],
    addEventListener() {},
  };
  app.runInNewContext({ document, localStorage });
  return { callout, button, dismiss: () => onDismiss(), mainFocused: () => focused };
}

test("unkeyed callout dismissal lasts until reload", () => {
  const localStorage = storage();
  const page = loadPage({ localStorage });
  assert.equal(page.button.hidden, false);
  page.dismiss();
  assert.equal(page.callout.hidden, true);
  assert.equal(page.mainFocused(), true);
  const reloaded = loadPage({ localStorage });
  assert.equal(reloaded.callout.hidden, false);
  assert.equal(reloaded.button.hidden, false);
});

test("keyed callout stays dismissed after reload", () => {
  const localStorage = storage();
  const page = loadPage({ key: dismissKey, localStorage });
  assert.equal(page.callout.hidden, false);
  assert.equal(page.button.hidden, false);
  page.dismiss();
  assert.equal(page.callout.hidden, true);
  assert.equal(localStorage.getItem(storageKey), "1");
  assert.equal(loadPage({ key: dismissKey, localStorage }).callout.hidden, true);
});

test("blocked localStorage still allows dismissal for the current page", () => {
  const blocked = () => { throw new Error("storage unavailable"); };
  const localStorage = { getItem: blocked, setItem: blocked };
  const page = loadPage({ key: dismissKey, localStorage });
  assert.equal(page.callout.hidden, false);
  assert.equal(page.button.hidden, false);
  page.dismiss();
  assert.equal(page.callout.hidden, true);
  assert.equal(page.mainFocused(), true);
  assert.equal(loadPage({ key: dismissKey, localStorage }).callout.hidden, false);
});

test("a callout without a dismiss control stays visible", () => {
  const localStorage = storage();
  localStorage.setItem(storageKey, "1");
  const page = loadPage({ key: dismissKey, dismissible: false, localStorage });
  assert.equal(page.callout.hidden, false);
});
