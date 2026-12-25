// Tools of type "custom" take free text instead of JSON. The provider has only functions, so each is
// offered as a function of one string, and the text is taken out of the call's JSON again.

/** The parameters of the function a custom tool becomes. */
export const CUSTOM_PARAMETERS = {
  type: "object",
  properties: { input: { type: "string", description: "The whole input of this tool, as plain text." } },
  required: ["input"],
  additionalProperties: false,
};

/** The text of a complete call. Arguments of another form are the text themselves: nothing the model wrote is lost. */
export function customInput(args: string): string {
  try {
    const value: unknown = JSON.parse(args);
    if (typeof value === "object" && value !== null && !Array.isArray(value)) {
      const { input } = value as { input?: unknown };
      if (typeof input === "string") return input;
      if (Object.keys(value).length === 0) return "";
    }
  } catch {
    // the text itself, below
  }
  return args;
}

const OPENING = /^\s*\{\s*"input"\s*:\s*"/;
const ESCAPES: Record<string, string> = { b: "\b", f: "\f", n: "\n", r: "\r", t: "\t" };

/** The text of one call while its JSON arrives. */
export class CustomInput {
  private buffer = "";
  private open = false;
  private closed = false;
  private sent = "";
  /** The first half of a character of two, until the second is there: alone it is no text. */
  private half = "";

  /** The text this piece of the arguments adds. */
  push(json: string): string {
    if (this.closed) return "";
    this.buffer += json;
    if (!this.open) {
      const m = OPENING.exec(this.buffer);
      if (!m) return "";
      this.open = true;
      this.buffer = this.buffer.slice(m[0].length);
    }
    let out = "";
    let i = 0;
    while (i < this.buffer.length) {
      const c = this.buffer[i];
      if (c === '"') {
        this.closed = true;
        break;
      }
      if (c !== "\\") {
        out += c;
        i++;
        continue;
      }
      // An escape cut in two waits for its other half.
      const kind = this.buffer[i + 1];
      if (kind === undefined || (kind === "u" && this.buffer.length < i + 6)) break;
      out += kind === "u" ? String.fromCharCode(Number.parseInt(this.buffer.slice(i + 2, i + 6), 16)) : (ESCAPES[kind] ?? kind);
      i += kind === "u" ? 6 : 2;
    }
    this.buffer = this.buffer.slice(i);
    out = this.half + out;
    this.half = /[\ud800-\udbff]$/.test(out) ? out.slice(-1) : "";
    if (this.half) out = out.slice(0, -1);
    this.sent += out;
    return out;
  }

  /** What the complete arguments have beyond the text told so far. */
  rest(args: string): string {
    const whole = customInput(args);
    return whole.startsWith(this.sent) ? whole.slice(this.sent.length) : "";
  }
}
