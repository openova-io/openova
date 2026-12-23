import assert from "node:assert/strict";
import { mkdtempSync, readdirSync, readFileSync, rmSync, statSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "node:test";
import { LruStore } from "../src/store.js";

const inDir = async (fn: (dir: string) => Promise<void>) => {
  const dir = mkdtempSync(join(tmpdir(), "axon-store-"));
  try {
    await fn(dir);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
};

test("memory: by organization, least recently used out first, gone after its time", async () => {
  let now = 0;
  const s = new LruStore({ maxBytes: 10, ttlMs: 100, now: () => now });
  await s.put("a", "one", "1234");
  assert.equal(await s.get("b", "one"), undefined);
  assert.equal(await s.delete("b", "one"), false);
  await s.put("a", "two", "1234");
  assert.equal(await s.get("a", "one"), "1234");
  await s.put("a", "three", "1234");
  assert.equal(await s.get("a", "two"), undefined);
  assert.equal(await s.get("a", "one"), "1234");
  await s.put("a", "big", "12345678901");
  assert.equal(await s.get("a", "big"), undefined);
  assert.equal(await s.get("a", "one"), "1234");
  now = 99;
  assert.equal(await s.get("a", "one"), "1234");
  now = 198;
  assert.equal(await s.get("a", "three"), undefined);
  assert.equal(await s.get("a", "one"), "1234");
  assert.equal(await s.delete("a", "one"), true);
  assert.equal(await s.delete("a", "one"), false);
  assert.deepEqual(s.stats(), { entries: 0, memoryBytes: 0, diskBytes: 0 });
});

test("ids that are no ids find nothing and are never written", async () => {
  await inDir(async (dir) => {
    const s = new LruStore({ maxBytes: 100, ttlMs: 1000, dir });
    for (const id of ["../x", "", "a/b", "a\0b", "x".repeat(200)]) {
      assert.equal(await s.get("o", id), undefined);
      assert.equal(await s.delete("o", id), false);
      await assert.rejects(s.put("o", id, "v"));
    }
    await s.put("../../etc", "id", "v");
    assert.deepEqual(readdirSync(dir).map((n) => /^[0-9a-f]{64}$/.test(n)), [true]);
  });
});

test("a directory: private files, read again after a restart, expired ones and leftovers removed", async () => {
  await inDir(async (dir) => {
    let now = Date.now();
    const o = { maxBytes: 5, ttlMs: 1000, dir, now: () => now };
    const s = new LruStore(o);
    await s.put("a", "one", "1111");
    await s.put("a", "two", "2222");
    assert.equal(s.stats().memoryBytes, 4);
    assert.equal(await s.get("a", "one"), "1111");
    for (const name of readdirSync(dir)) assert.equal(statSync(join(dir, name)).mode & 0o777, 0o600);
    assert.equal(statSync(dir).mode & 0o777, 0o700);
    const leftover = `${"a".repeat(64)}.00000000-0000-0000-0000-000000000000.tmp`;
    writeFileSync(join(dir, leftover), "half");
    writeFileSync(join(dir, "someone-elses.json"), "keep");
    const again = new LruStore(o);
    assert.ok(!readdirSync(dir).includes(leftover));
    assert.equal(await again.get("a", "two"), "2222");
    assert.equal(await again.get("b", "two"), undefined);
    assert.equal(await again.delete("a", "two"), true);
    assert.equal(await new LruStore(o).get("a", "two"), undefined);
    now += 1001;
    new LruStore(o);
    assert.deepEqual(readdirSync(dir), ["someone-elses.json"]);
    assert.equal(readFileSync(join(dir, "someone-elses.json"), "utf8"), "keep");
  });
});

test("the directory has its own limit, and a delete during a write wins", async () => {
  await inDir(async (dir) => {
    const s = new LruStore({ maxBytes: 100, maxDiskBytes: 8, ttlMs: 1000, dir });
    await s.put("a", "one", "1111");
    await s.put("a", "two", "2222");
    await s.put("a", "three", "3333");
    assert.equal(await s.get("a", "one"), undefined);
    assert.equal(s.stats().diskBytes, 8);
    const writing = s.put("a", "four", "4444");
    await s.delete("a", "four");
    await writing;
    assert.equal(await s.get("a", "four"), undefined);
    assert.equal(readdirSync(dir).length, 1);
  });
});

test("one organization cannot push out the others, in memory or in the directory, before or after a restart", async () => {
  const memory = new LruStore({ maxBytes: 10, ttlMs: 1000 });
  await memory.put("a", "one", "1234");
  for (const id of ["x", "y", "z"]) await memory.put("b", id, "123456");
  assert.equal(await memory.get("a", "one"), "1234");
  assert.equal(await memory.get("b", "y"), undefined);
  assert.equal(await memory.get("b", "z"), "123456");
  assert.equal(memory.stats().memoryBytes, 10);
  await inDir(async (dir) => {
    const o = { maxBytes: 10, maxDiskBytes: 10, ttlMs: 1000, dir };
    let s = new LruStore(o);
    await s.put("a", "one", "1234");
    for (const id of ["x", "y"]) await s.put("b", id, "123456");
    assert.equal(await s.get("a", "one"), "1234");
    s = new LruStore(o);
    for (const id of ["z", "w"]) await s.put("b", id, "123456");
    assert.equal(await s.get("a", "one"), "1234");
    assert.equal(await s.get("b", "w"), "123456");
    assert.deepEqual(s.stats(), { entries: 2, memoryBytes: 10, diskBytes: 10 });
  });
});

test("a value being replaced is the new one, never missing, and the last of two stays", async () => {
  await inDir(async (dir) => {
    // nothing stays in memory, as after a restart
    const s = new LruStore({ maxBytes: 1, ttlMs: 1000, dir });
    await s.put("a", "x", "old");
    const [read] = await Promise.all([s.get("a", "x"), s.put("a", "x", "newer")]);
    assert.equal(read, "newer");
    await Promise.all([s.put("a", "x", "o".repeat(4_000_000)), s.put("a", "x", "last")]);
    assert.equal(await s.get("a", "x"), "last");
    assert.deepEqual(readdirSync(dir).length, 1);
  });
});

test("has is no use, touch is one; a value too large leaves the one before", async () => {
  let now = 0;
  const s = new LruStore({ maxBytes: 10, ttlMs: 100, now: () => now });
  await s.put("a", "one", "1");
  await s.put("a", "two", "2");
  now = 60;
  assert.deepEqual([s.has("a", "one"), s.has("b", "one"), s.has("a", "../x")], [true, false, false]);
  await s.touch("a", "two");
  await s.touch("a", "none");
  await s.put("a", "two", "12345678901");
  now = 120;
  assert.deepEqual([s.has("a", "one"), await s.get("a", "one"), await s.get("a", "two")], [false, undefined, "2"]);
});
