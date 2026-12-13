// One call to the portal with the signed-in developer's token. A refused call becomes an ApiError
// that carries the status, the sentence of the body ({"error": "<sentence>"}) and, for a form the
// rules refuse, every broken rule ({"errors": ["<sentence>", ...]}).

export type Fetch = typeof fetch;

export class ApiError extends Error {
  constructor(
    readonly status: number,
    readonly sentence: string,
    readonly rules: string[] = [],
  ) {
    super(`${sentence} (HTTP ${status})`);
  }
}

export async function call(fetchFn: Fetch, token: () => string, url: string, init: RequestInit = {}): Promise<Response> {
  const headers = new Headers(init.headers);
  headers.set("Authorization", `Bearer ${token()}`);
  const res = await fetchFn(url, { ...init, headers });
  if (res.ok) return res;
  let sentence = `the portal answered HTTP ${res.status}`;
  let rules: string[] = [];
  try {
    const body = (await res.json()) as { error?: unknown; errors?: unknown };
    if (typeof body.error === "string" && body.error !== "") sentence = body.error;
    if (Array.isArray(body.errors)) rules = body.errors.filter((e): e is string => typeof e === "string");
  } catch {
    // a body that is not JSON keeps the sentence with the status
  }
  throw new ApiError(res.status, sentence, rules);
}

export async function callJSON<T>(fetchFn: Fetch, token: () => string, url: string, init: RequestInit = {}): Promise<T> {
  return (await (await call(fetchFn, token, url, init)).json()) as T;
}

// describe turns an error into the line a screen shows.
export function describe(err: unknown): string {
  if (err instanceof ApiError) return `Refused: ${err.sentence}`;
  return err instanceof Error ? err.message : String(err);
}
