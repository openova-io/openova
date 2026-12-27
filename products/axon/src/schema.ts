// A caller's JSON Schema in the subset the provider compiles to a grammar. What the grammar cannot
// hold is not dropped: it moves into the description, where the model still reads it.
import { HttpError } from "./core.js";

type Json = Record<string, unknown>;

/** Deepest nesting of any JSON a caller passes through; far below what overflows the stack. */
export const MAX_JSON_DEPTH = 100;
/** Before the keywords that moved into a description, as JSON. */
export const CONSTRAINTS = "Constraints: ";
/** Normalising may copy (a union beside properties); this bounds the work of a hostile schema. */
const MAX_NODES = 20_000;

const FORMATS = new Set(["date-time", "time", "date", "duration", "email", "hostname", "uri", "ipv4", "ipv6", "uuid"]);
/** Keywords that say what a value is; the provider refuses them beside anyOf. */
const STRUCTURE = ["type", "properties", "required", "additionalProperties", "items", "enum", "const", "format", "minItems"];
const KEPT = new Set(["title", "default", "const"]);
/** Keywords that say nothing to the model. */
const DROPPED = new Set(["$schema", "$id", "$comment", "$anchor", "readOnly", "writeOnly", "deprecated", "nullable", "discriminator"]);
const COMBINERS = ["$ref", "anyOf", "oneOf", "allOf"];

export function isObject(v: unknown): v is Json {
  return typeof v === "object" && v !== null && !Array.isArray(v);
}

export function tooDeep(v: unknown, limit = MAX_JSON_DEPTH): boolean {
  if (typeof v !== "object" || v === null) return false;
  if (limit === 0) return true;
  for (const x of Object.values(v)) if (tooDeep(x, limit - 1)) return true;
  return false;
}

const has = (o: Json, key: string) => Object.hasOwn(o, key);
const primitive = (v: unknown) => typeof v !== "object" || v === null;

/** The part of `root` a local reference names: "#", "#/$defs/x", "#/properties/x/items". */
export function refTarget(root: Json, ref: string): unknown {
  if (ref !== "#" && !ref.startsWith("#/")) return undefined;
  let at: unknown = root;
  for (const step of ref.split("/").slice(1)) {
    let key = step;
    try {
      key = decodeURIComponent(step);
    } catch {
      // not percent-encoded: as it stands
    }
    key = key.replace(/~1/g, "/").replace(/~0/g, "~");
    if (typeof at !== "object" || at === null || !Object.hasOwn(at, key)) return undefined;
    at = (at as Json)[key];
  }
  return at;
}

/** Whether following the schema and its references leads back into a part that is still being followed. */
function recursive(root: Json): boolean {
  const state = new Map<object, "open" | "done">();
  const visit = (v: unknown, depth: number): boolean => {
    if (typeof v !== "object" || v === null) return false;
    const seen = state.get(v);
    if (seen) return seen === "open";
    // a chain of references longer than any real one: handled as one without an end, before the stack is
    if (depth > 1000) return true;
    state.set(v, "open");
    const ref = (v as Json).$ref;
    if (typeof ref === "string" && visit(refTarget(root, ref), depth + 1)) return true;
    for (const x of Object.values(v)) if (visit(x, depth + 1)) return true;
    state.set(v, "done");
    return false;
  };
  return visit(root, 0);
}

const strings = (v: unknown): string[] => (Array.isArray(v) ? v.filter((x) => typeof x === "string") : []);

/** Both schemas at once; `b` wins where they name the same thing. */
export function merge(a: Json, b: Json): Json {
  const out: Json = { ...a, ...b };
  if (isObject(a.properties) && isObject(b.properties)) out.properties = { ...a.properties, ...b.properties };
  if (Array.isArray(a.required) && Array.isArray(b.required)) out.required = [...new Set([...a.required, ...b.required])];
  return out;
}

/** The root in place of a root that only points at a definition, as schema generators write it. */
function resolveRoot(schema: Json): Json {
  const m = typeof schema.$ref === "string" ? /^#\/(\$defs|definitions)\/([^/]+)$/.exec(schema.$ref) : null;
  const defs = m && schema[m[1]];
  const target = m && isObject(defs) && has(defs, m[2]) ? defs[m[2]] : undefined;
  if (!m || !isObject(target)) return schema;
  const { $ref: _ref, ...rest } = schema;
  return merge(rest, target);
}

export interface Normalized {
  schema: Json;
  /** No grammar can hold it, and the caller must ask for it in another way. */
  open: boolean;
  /** Properties that are not required, and schemas that are unions: the provider limits both per request. */
  optional: number;
  unions: number;
}

/**
 * The schema as the provider takes it. It is `open` when it holds a map (an object that lists no
 * keys: the grammar closes every object, so it could only ever answer {} there) or is recursive.
 * Throws 400 naming `param` when the root is not an object schema.
 */
export function normalizeSchema(input: unknown, param: string): Normalized {
  const bad = (message: string) => new HttpError(400, "invalid_request", `Invalid schema for '${param}': ${message}`, undefined, param);
  if (!isObject(input)) throw bad("expected a JSON Schema object.");
  if (tooDeep(input)) throw bad(`it is nested deeper than ${MAX_JSON_DEPTH} levels.`);
  let open = false;
  let optional = 0;
  let unions = 0;
  let nodes = 0;

  const map = (o: Json): Json => Object.fromEntries(Object.entries(o).map(([k, v]) => [k, normalize(v)]));

  function normalize(value: unknown, isRoot = false): Json {
    if (++nodes > MAX_NODES) throw bad("it is too large.");
    if (!isObject(value)) return {};
    let s = value;
    // the provider takes nothing beside a reference
    if (typeof s.$ref === "string") return { $ref: s.$ref };

    if (Array.isArray(s.allOf) && s.allOf.length > 0) {
      const { allOf, ...rest } = s;
      const parts = (allOf as unknown[]).filter(isObject);
      if (parts.every((p) => !COMBINERS.some((k) => has(p, k)))) {
        s = parts.reduce(merge, rest);
      } else if (parts.length === 1 && !STRUCTURE.some((k) => has(rest, k))) {
        return normalize({ ...rest, ...parts[0] }, isRoot);
      }
    }
    if (Array.isArray(s.oneOf) && s.oneOf.length > 0 && !has(s, "anyOf")) {
      const { oneOf, ...rest } = s;
      s = { ...rest, anyOf: oneOf };
    }
    if (!isRoot && Array.isArray(s.anyOf) && s.anyOf.length > 0) {
      // what stands beside the union belongs to each of its branches
      const base = Object.fromEntries(Object.entries(s).filter(([k]) => STRUCTURE.includes(k)));
      if (Object.keys(base).length > 0) {
        const rest = Object.fromEntries(Object.entries(s).filter(([k]) => !STRUCTURE.includes(k)));
        s = { ...rest, anyOf: s.anyOf.map((b) => (isObject(b) && !has(b, "$ref") ? merge(base, b) : b)) };
      }
    }

    const out: Json = {};
    const notes: Json = {};
    const types = Array.isArray(s.type) ? s.type : [s.type];
    const object = types.includes("object") || (s.type === undefined && isObject(s.properties));
    for (const [key, v] of Object.entries(s)) {
      if (v === undefined || DROPPED.has(key) || key.startsWith("x-") || key === "description" || key === "additionalProperties") continue;
      if (key === "type" && (typeof v === "string" || Array.isArray(v))) out.type = v;
      else if ((key === "properties" || key === "$defs" || key === "definitions") && isObject(v)) out[key] = map(v);
      else if (key === "required" && Array.isArray(v)) {
        // a closed object cannot hold a key it does not list
        const props = isObject(s.properties) ? s.properties : {};
        out.required = [...new Set(strings(v))].filter((k) => has(props, k));
      } else if (key === "items" && isObject(v)) out.items = normalize(v);
      else if (key === "anyOf" && !isRoot && Array.isArray(v) && v.length > 0) out.anyOf = v.map((x) => normalize(x));
      else if (key === "allOf" && !isRoot && Array.isArray(v) && v.length > 0) out.allOf = v.map((x) => normalize(x));
      else if (key === "enum" && Array.isArray(v) && v.length > 0 && v.every(primitive)) out.enum = v;
      else if (key === "format" && typeof v === "string" && FORMATS.has(v)) out.format = v;
      else if (key === "minItems" && (v === 0 || v === 1)) out.minItems = v;
      else if (KEPT.has(key) && (key !== "const" || primitive(v))) out[key] = v;
      else {
        if (key === "minItems" && typeof v === "number" && v > 1) out.minItems = 1;
        notes[key] = v;
      }
    }
    if (object) {
      out.type ??= "object";
      const extra = s.additionalProperties;
      const listed = isObject(s.properties) && Object.keys(s.properties).length > 0;
      if (!listed && (extra !== false || has(s, "patternProperties"))) open = true;
      if (isObject(extra)) notes.additionalProperties = extra;
      out.additionalProperties = false;
    }
    if (s.nullable === true && typeof out.type === "string" && out.type !== "null") {
      out.type = [out.type, "null"];
      if (Array.isArray(out.enum) && !out.enum.includes(null)) out.enum = [...out.enum, null];
    }
    if (isObject(out.properties)) optional += Object.keys(out.properties).length - strings(out.required).length;
    if (out.anyOf || Array.isArray(out.type)) unions++;
    const said = typeof s.description === "string" ? s.description : "";
    const more = Object.keys(notes).length > 0 ? `${CONSTRAINTS}${JSON.stringify(notes)}` : "";
    if (said || more) out.description = [said, more].filter(Boolean).join("\n");
    return out;
  }

  let root = resolveRoot(input);
  if (root.type === undefined && isObject(root.properties)) root = { type: "object", ...root };
  if (root.type !== "object") throw bad(`the root must be an object schema (type "object").`);
  const schema = normalize(root, true);
  return { schema, open: open || recursive(root), optional, unions };
}
