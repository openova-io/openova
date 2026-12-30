// The settings the portal serves at /portal/v1/config: the realm the developer signs in to, the
// public client of the screens, and the trial address the console sends to (empty: none).

import type { Fetch } from "./http.js";

export interface Config {
  issuer: string;
  clientId: string;
  trialUrl: string;
}

function address(v: unknown): boolean {
  if (typeof v !== "string") return false;
  try {
    const u = new URL(v);
    return u.protocol === "https:" || u.protocol === "http:";
  } catch {
    return false;
  }
}

export function parseConfig(raw: unknown): Config {
  const c = (raw ?? {}) as Record<string, unknown>;
  if (!address(c.issuer)) throw new Error("the portal settings: issuer is not an address");
  if (typeof c.clientId !== "string" || c.clientId === "") throw new Error("the portal settings: clientId is missing");
  const trial = c.trialUrl ?? "";
  if (trial !== "" && !address(trial)) throw new Error("the portal settings: trialUrl is not an address");
  return { issuer: String(c.issuer).replace(/\/+$/, ""), clientId: c.clientId, trialUrl: String(trial).replace(/\/+$/, "") };
}

export async function loadConfig(fetchFn: Fetch): Promise<Config> {
  const res = await fetchFn("/portal/v1/config");
  if (!res.ok) throw new Error(`the portal settings: HTTP ${res.status}`);
  return parseConfig(await res.json());
}
