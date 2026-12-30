// The kept responses of POST /v1/responses: in memory, and in a directory when one is given.
import { createHash, randomUUID } from "node:crypto";
import { chmodSync, mkdirSync, readdirSync, rmSync, statSync } from "node:fs";
import { readFile, rename, rm, utimes, writeFile } from "node:fs/promises";
import { join } from "node:path";

/** Values belong to one organization: another one's id answers like an unknown id. */
export interface ResponseStore {
  /** A read is a use: the time to live starts again. */
  get(organization: string, id: string): Promise<string | undefined>;
  put(organization: string, id: string, value: string): Promise<void>;
  delete(organization: string, id: string): Promise<boolean>;
  /** Whether there is one; this is no use. */
  has(organization: string, id: string): boolean;
  /** A use without a read. */
  touch(organization: string, id: string): Promise<void>;
}

export interface StoreOptions {
  /**
   * Bytes held in memory. Beyond it the organization that holds the most loses its least recently
   * used ones, so that none can push out the others (from memory only when there is a directory).
   */
  maxBytes: number;
  ttlMs: number;
  /** Survives a restart: one file per response, mode 0600. */
  dir?: string;
  /** Bytes held in the directory, shared out alike. */
  maxDiskBytes?: number;
  now?: () => number;
  log?: (line: string) => void;
}

/** writing: its file is not there yet, so the value stays in memory. */
interface Entry { size: number; expiresAt: number; value?: string; writing?: boolean }

/** What one organization holds, by file name, least recently used first. */
interface Share { all: Set<string>; loaded: Set<string>; memory: number; disk: number }

const SAFE_ID = /^[A-Za-z0-9_-]{1,128}$/;

export class LruStore implements ResponseStore {
  /** By file name, least recently used first. */
  private entries = new Map<string, Entry>();
  private shares = new Map<string, Share>();
  private memory = 0;
  private disk = 0;
  private now: () => number;

  constructor(private o: StoreOptions) {
    this.now = o.now ?? Date.now;
    if (o.dir) this.scan(o.dir);
  }

  async get(organization: string, id: string): Promise<string | undefined> {
    const key = this.key(organization, id);
    const entry = key === undefined ? undefined : this.entries.get(key);
    if (key === undefined || !entry) return undefined;
    if (entry.expiresAt <= this.now()) {
      await this.drop(key);
      return undefined;
    }
    let value = entry.value;
    if (value === undefined) {
      try {
        value = await readFile(this.path(key), "utf8");
      } catch {
        value = undefined;
      }
      // Deleted while it was read, or replaced: then the new one is meant.
      if (this.entries.get(key) !== entry) return this.get(organization, id);
      if (value === undefined) {
        await this.drop(key);
        return undefined;
      }
    }
    await this.used(key, entry, value);
    return value;
  }

  has(organization: string, id: string): boolean {
    const entry = this.entries.get(this.key(organization, id) ?? "");
    return entry !== undefined && entry.expiresAt > this.now();
  }

  async touch(organization: string, id: string): Promise<void> {
    const key = this.key(organization, id) ?? "";
    const entry = this.entries.get(key);
    if (entry && entry.expiresAt > this.now()) await this.used(key, entry, entry.value);
  }

  private async used(key: string, entry: Entry, value: string | undefined): Promise<void> {
    this.forget(key);
    entry.expiresAt = this.now() + this.o.ttlMs;
    if (entry.size <= this.o.maxBytes) entry.value = value;
    this.add(key, entry);
    this.trim();
    // The file's time is the time of its last use: that is what a restart reads.
    if (this.o.dir) await utimes(this.path(key), this.now() / 1000, this.now() / 1000).catch(() => undefined);
  }

  async put(organization: string, id: string, value: string): Promise<void> {
    const key = this.key(organization, id);
    if (key === undefined) throw new Error("unsafe response id");
    const size = Buffer.byteLength(value);
    if (!this.o.dir && size > this.o.maxBytes) return this.o.log?.("response not kept: larger than the store");
    this.forget(key);
    const entry: Entry = { size, expiresAt: this.now() + this.o.ttlMs, value, writing: this.o.dir !== undefined };
    this.add(key, entry);
    this.sweep();
    this.trim();
    if (!this.o.dir) return;
    // Written aside and renamed, so that no reader finds half a file.
    const temp = this.path(`${key}.${randomUUID()}.tmp`);
    try {
      await writeFile(temp, value, { mode: 0o600, flag: "wx" });
      await utimes(temp, this.now() / 1000, this.now() / 1000);
      // Replaced while it was written: the newer one puts its own file there.
      if (this.entries.has(key) && this.entries.get(key) !== entry) return await rm(temp, { force: true });
      await rename(temp, this.path(key));
      // Deleted or dropped while it was written.
      if (!this.entries.has(key)) await rm(this.path(key), { force: true });
    } catch (err) {
      await rm(temp, { force: true }).catch(() => undefined);
      this.o.log?.(`response not written: ${(err as NodeJS.ErrnoException).code ?? "error"}`);
    }
    entry.writing = false;
    this.trim();
  }

  async delete(organization: string, id: string): Promise<boolean> {
    const key = this.key(organization, id);
    const entry = key === undefined ? undefined : this.entries.get(key);
    if (key === undefined || !entry) return false;
    await this.drop(key);
    return entry.expiresAt > this.now();
  }

  stats(): { entries: number; memoryBytes: number; diskBytes: number } {
    return { entries: this.entries.size, memoryBytes: this.memory, diskBytes: this.disk };
  }

  /**
   * A digest: the name on disk is safe whatever the organization is called, and does not tell it.
   * Its first 16 digits are the organization's own, so that a restart still knows whose a file is.
   */
  private key(organization: string, id: string): string | undefined {
    const digest = (text: string) => createHash("sha256").update(text).digest("hex");
    return SAFE_ID.test(id) ? digest(organization).slice(0, 16) + digest(`${organization}\0${id}`).slice(0, 48) : undefined;
  }

  private path(name: string): string {
    return join(this.o.dir as string, name);
  }

  private add(key: string, entry: Entry): void {
    const owner = key.slice(0, 16);
    let share = this.shares.get(owner);
    if (!share) this.shares.set(owner, (share = { all: new Set(), loaded: new Set(), memory: 0, disk: 0 }));
    this.entries.set(key, entry);
    share.all.add(key);
    if (entry.value !== undefined) {
      share.loaded.add(key);
      share.memory += entry.size;
      this.memory += entry.size;
    }
    if (this.o.dir) {
      share.disk += entry.size;
      this.disk += entry.size;
    }
  }

  /** Takes the value out of memory; the entry stays. */
  private unload(key: string): void {
    const entry = this.entries.get(key);
    const share = this.shares.get(key.slice(0, 16));
    if (!entry || !share?.loaded.delete(key)) return;
    share.memory -= entry.size;
    this.memory -= entry.size;
    entry.value = undefined;
  }

  private forget(key: string): void {
    const entry = this.entries.get(key);
    const share = this.shares.get(key.slice(0, 16));
    if (!entry || !share) return;
    this.unload(key);
    this.entries.delete(key);
    share.all.delete(key);
    if (this.o.dir) {
      share.disk -= entry.size;
      this.disk -= entry.size;
    }
    if (share.all.size === 0) this.shares.delete(key.slice(0, 16));
  }

  private async drop(key: string): Promise<void> {
    this.forget(key);
    if (this.o.dir) await rm(this.path(key), { force: true }).catch(() => undefined);
  }

  /** Every use renews the time to live, so the order of use is the order of expiry. */
  private sweep(): void {
    for (const [key, entry] of this.entries) {
      if (entry.expiresAt > this.now()) return;
      void this.drop(key);
    }
  }

  private trim(): void {
    while (this.memory > this.o.maxBytes) {
      const key = this.oldest("memory");
      // Everything it holds is being written: trimmed when that is done.
      if (key === undefined) break;
      if (this.o.dir) this.unload(key);
      else this.forget(key);
    }
    while (this.disk > (this.o.maxDiskBytes ?? 1024 ** 3)) void this.drop(this.oldest("disk") as string);
  }

  /** The least recently used entry of the organization that holds the most. */
  private oldest(where: "memory" | "disk"): string | undefined {
    let most: Share | undefined;
    for (const share of this.shares.values()) if (!most || share[where] > most[where]) most = share;
    for (const key of (where === "disk" ? most?.all : most?.loaded) ?? []) if (where === "disk" || !this.entries.get(key)?.writing) return key;
    return undefined;
  }

  private scan(dir: string): void {
    mkdirSync(dir, { recursive: true, mode: 0o700 });
    try {
      chmodSync(dir, 0o700);
    } catch {
      // A mounted volume may belong to another user; the files are 0600 either way.
    }
    const found: { key: string; size: number; usedAt: number }[] = [];
    for (const name of readdirSync(dir)) {
      const file = join(dir, name);
      // Only our own names are touched: the directory may hold other state.
      if (/^[0-9a-f]{64}\.[0-9a-f-]{36}\.tmp$/.test(name)) rmSync(file, { force: true });
      if (!/^[0-9a-f]{64}$/.test(name)) continue;
      const s = statSync(file, { throwIfNoEntry: false });
      if (!s?.isFile()) continue;
      if (s.mtimeMs + this.o.ttlMs <= this.now()) rmSync(file, { force: true });
      else found.push({ key: name, size: s.size, usedAt: s.mtimeMs });
    }
    for (const f of found.sort((a, b) => a.usedAt - b.usedAt)) {
      this.add(f.key, { size: f.size, expiresAt: f.usedAt + this.o.ttlMs });
    }
    this.trim();
  }
}
