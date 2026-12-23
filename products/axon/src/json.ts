// What a JSON text will take once it is parsed, told from the text alone.

/** Deeper than any real request. Past some thousand levels JSON.stringify runs out of stack. */
export const MAX_DEPTH = 256;

/** In a text that is JSON of its own these begin an object, an array, a value or an entry, written as \u007b and so on too. */
const COSTS: Record<string, number> = { "7b": 256, "5b": 256, "2c": 32, "3a": 48 };

/**
 * `cost`: about what the text takes in memory once parsed, over its own bytes: an object of two
 * characters takes far more than they do. The figures cover what the routes build from it too.
 * `depth`: how deep its objects and arrays are nested.
 */
function weigh(text: string): { cost: number; depth: number } {
  let cost = 0;
  let open = 0;
  let depth = 0;
  let quoted = false;
  for (let i = 0; i < text.length; i++) {
    const c = text.charCodeAt(i);
    if (c === 0x22) quoted = !quoted;
    else if (c === 0x5c && quoted) {
      i++; // the character after a backslash is no quote
      if (text.startsWith("u00", i)) cost += COSTS[text.slice(i + 3, i + 5).toLowerCase()] ?? 0;
    }
    else if (c === 0x7b || c === 0x5b) { // { [
      cost += 256;
      if (!quoted && ++open > depth) depth = open;
    } else if ((c === 0x7d || c === 0x5d) && !quoted) open--;
    else if (c === 0x2c) cost += 32; // ,
    else if (c === 0x3a) cost += 48; // : a key of its own costs more than its text
  }
  return { cost, depth };
}

/** The memory a kept JSON text takes when it is read: itself, and what comes out of it. */
export const costOf = (text: string): number => text.length + weigh(text).cost;

export class TooDeep extends SyntaxError {
  constructor() {
    super(`The JSON is nested too deeply: at most ${MAX_DEPTH} levels.`);
  }
}

/** The memory that parsing takes over the text itself; throws for a text that is nested too deeply. */
export function parsedCost(text: string): number {
  const { cost, depth } = weigh(text);
  if (depth > MAX_DEPTH) throw new TooDeep();
  return cost;
}

/** JSON.parse for a text within a request: a string there may hold what the request itself may not. */
export function parseJson(text: string): unknown {
  parsedCost(text);
  return JSON.parse(text);
}
