import assert from "node:assert/strict";
import { test } from "node:test";
import { CustomInput, customInput } from "../src/custom.js";

const TEXTS = ["", "plain", 'say "hi" \\ and\nnew\tline / é 漢字 😀', "\u0000\u001f end", '{"input":"nested"}'];

test("the text of a whole call", () => {
  for (const text of TEXTS) assert.equal(customInput(JSON.stringify({ input: text })), text);
  assert.equal(customInput("{}"), "");
  // another form is kept as it is
  for (const other of ["", "not json", '{"input":5}', '["a"]', '{"other":"x"}']) assert.equal(customInput(other), other);
});

test("the same text comes out however the JSON is cut", () => {
  for (const text of TEXTS) {
    const json = JSON.stringify({ input: text });
    const escaped = `{ "input" : "${[...text].map((c) => [...Array(c.length).keys()].map((i) => `\\u${c.charCodeAt(i).toString(16).padStart(4, "0")}`).join("")).join("")}" }`;
    for (const args of [json, escaped]) {
      for (let size = 1; size <= args.length; size++) {
        const reader = new CustomInput();
        let out = "";
        for (let i = 0; i < args.length; i += size) out += reader.push(args.slice(i, i + size));
        assert.equal(out + reader.rest(args), text);
        assert.equal(out, text);
      }
    }
  }
});

test("arguments of another form come whole at the end", () => {
  const reader = new CustomInput();
  assert.equal(reader.push('{"input":'), "");
  assert.equal(reader.push("5}"), "");
  assert.equal(reader.rest('{"input":5}'), '{"input":5}');
});

test("half a character is never sent alone", () => {
  const args = '{"input":"a\\ud83d\\ude00b\\ud83d"}';
  for (let cut = 1; cut < args.length; cut++) {
    const r = new CustomInput();
    const pieces = [r.push(args.slice(0, cut)), r.push(args.slice(cut))];
    assert.ok(pieces.every((p) => (p as unknown as { isWellFormed(): boolean }).isWellFormed()), `${cut}: ${JSON.stringify(pieces)}`);
    assert.equal(pieces.join("") + r.rest(args), "a\ud83d\ude00b\ud83d");
  }
});
