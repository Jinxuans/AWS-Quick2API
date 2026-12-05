// One fetch wrapper for every /admin call. A 401 reaches onUnauthorized so the
// shell can show the sign-in page; other failures throw an ApiError carrying
// the server's error code and message.

export class ApiError extends Error {
  code: string;
  status: number;
  unauthorized: boolean;
  constructor(message: string, status: number, code = "") {
    super(message);
    this.status = status;
    this.code = code;
    this.unauthorized = status === 401;
  }
}

let onUnauthorized: () => void = () => {};
export function setUnauthorizedHandler(fn: () => void) {
  onUnauthorized = fn;
}

interface Options {
  method?: string;
  body?: unknown;
  /** Do not trigger the sign-in page on 401 (login and logout themselves). */
  quiet?: boolean;
  signal?: AbortSignal;
}

export async function api<T = unknown>(path: string, opts: Options = {}): Promise<T> {
  const headers: Record<string, string> = { "X-Requested-With": "quick2api-ui" };
  if (opts.body !== undefined) headers["Content-Type"] = "application/json";
  const resp = await fetch(path, {
    method: opts.method ?? (opts.body !== undefined ? "POST" : "GET"),
    headers,
    body: opts.body !== undefined ? JSON.stringify(opts.body) : undefined,
    credentials: "same-origin",
    cache: "no-store",
    signal: opts.signal,
  });
  let data: unknown = null;
  try {
    data = await resp.json();
  } catch {
    data = null;
  }
  if (!resp.ok) {
    const err = (data as { error?: { message?: string; code?: string } } | null)?.error;
    const e = new ApiError(err?.message || `HTTP ${resp.status}`, resp.status, err?.code);
    if (e.unauthorized && !opts.quiet) onUnauthorized();
    throw e;
  }
  return data as T;
}

export function isAbort(e: unknown): boolean {
  return e instanceof DOMException && e.name === "AbortError";
}

export function errMessage(e: unknown): string {
  return e instanceof Error ? e.message : String(e);
}
