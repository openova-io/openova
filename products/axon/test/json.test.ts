// What a JSON text takes once it is parsed, told before it is.
import { test } from "node:test";
import assert from "node:assert/strict";
import { costOf, MAX_DEPTH, parseJson, TooDeep } from "../src/json.js";

const taken = (text: string) => costOf(text) - text.length;

test("objects, arrays, entries and keys cost more than their text, inside a string too", () => {
  assert.equal(taken('"a, b: c"'), 32 + 48);
  assert.ok(taken(`[${"{},".repeat(1000)}{}]`) > 250_000);
  const inside = JSON.stringify({ arguments: `[${"{},".repeat(1000)}{}]` });
  assert.ok(taken(inside) > 250_000);
  // an escaped brace is one for whoever parses the string, an escaped letter is not, nor what follows a backslash of its own
  for (const brace of ["\\u007b", "\\u007B", "\\u005b"]) assert.equal(taken(`"${brace.repeat(10)}"`), 2560);
  assert.equal(taken(`"${"\\u002c\\u003a".repeat(10)}"`), 800);
  assert.equal(taken(`"${"\\u0633\\u0041\\\\u007b".repeat(10)}"`), 0);
});

test("depth is that of the text itself, not of the strings in it", () => {
  const nested = (n: number) => "[".repeat(n) + "]".repeat(n);
  assert.doesNotThrow(() => parseJson(nested(MAX_DEPTH)));
  assert.throws(() => parseJson(nested(MAX_DEPTH + 1)), TooDeep);
  assert.doesNotThrow(() => parseJson(JSON.stringify(nested(9999))));
});
