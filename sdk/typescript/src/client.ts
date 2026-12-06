// The hand-written part of the Holdfast client: transport, errors and helpers.
// The typed methods themselves (one per operation) are generated from the
// server's operation registry into generated.ts.

import { Operations, type StateDoc } from "./generated.ts";

/** The server address used when neither url nor HOLDFAST_URL is given. */
export const DEFAULT_URL = "http://localhost:4653";

/** Options for {@link Holdfast}. */
export interface HoldfastOptions {
  /** The server, for example http://localhost:4653. Defaults to HOLDFAST_URL, else {@link DEFAULT_URL}. */
  url?: string;
  /** The namespace used by calls that do not name one. Defaults to the server's default namespace. */
  namespace?: string;
  /** Sent as a bearer token. Defaults to HOLDFAST_API_KEY. */
  apiKey?: string;
  /** Milliseconds to wait for each call. Default 30000. */
  timeoutMs?: number;
  /** The fetch to use. Defaults to the global fetch. */
  fetch?: typeof fetch;
}

/**
 * A failed call.
 *
 * Branch on `code` (for example `not_found` or `version_conflict`; the full list is in
 * docs/api.md). `message` says what was wrong and how to fix the call, and is written to be
 * shown to a person or a model. `details` carries structured context when there is any.
 * `status` is the HTTP status, or undefined when the server could not be reached.
 */
export class HoldfastError extends Error {
  readonly code: string;
  readonly details: Record<string, unknown>;
  readonly status: number | undefined;

  constructor(
    code: string,
    message: string,
    details: Record<string, unknown> = {},
    status?: number,
    options?: { cause?: unknown },
  ) {
    super(message, options);
    this.name = "HoldfastError";
    this.code = code;
    this.details = details;
    this.status = status;
  }
}

/** Options for {@link Holdfast.updateState}. */
export interface UpdateStateOptions {
  /** Namespace to work in. Defaults to the client's namespace. */
  namespace?: string;
  /** How many times to read and write before giving up on conflicts. Default 10. */
  attempts?: number;
}

// process.env where there is one (Node, Bun, Deno with permissions); edge runtimes have none.
function env(name: string): string | undefined {
  const holder = globalThis as { process?: { env?: Record<string, string | undefined> } };
  return holder.process?.env?.[name];
}

function errorObject(body: unknown): { code: string; message: string; details?: Record<string, unknown> } | undefined {
  if (typeof body !== "object" || body === null || !("error" in body)) return undefined;
  const error = (body as { error: unknown }).error;
  if (typeof error !== "object" || error === null) return undefined;
  const { code, message, details } = error as Record<string, unknown>;
  if (typeof code !== "string" || typeof message !== "string") return undefined;
  return { code, message, details: typeof details === "object" && details !== null ? (details as Record<string, unknown>) : {} };
}

/**
 * A client for a Holdfast server.
 *
 * Every operation is a method named after it in camelCase, taking its arguments as one object
 * whose fields are those of the JSON API, and returning a typed result:
 *
 * ```ts
 * import { Holdfast } from "holdfast-sdk";
 *
 * const hf = new Holdfast({ namespace: "my-agent" });
 * const { memory } = await hf.memoryAdd({ content: "Ada prefers TypeScript." });
 * console.log(memory.id);
 * ```
 */
export class Holdfast extends Operations {
  readonly url: string;
  readonly namespace: string | undefined;
  readonly #apiKey: string;
  readonly #timeoutMs: number;
  readonly #fetch: typeof fetch;

  constructor(options: HoldfastOptions = {}) {
    super();
    this.url = (options.url ?? env("HOLDFAST_URL") ?? DEFAULT_URL).replace(/\/+$/, "");
    this.namespace = options.namespace;
    this.#apiKey = options.apiKey ?? env("HOLDFAST_API_KEY") ?? "";
    this.#timeoutMs = options.timeoutMs ?? 30_000;
    const f = options.fetch ?? globalThis.fetch;
    if (typeof f !== "function") {
      throw new TypeError("no fetch is available: run on Node 20 or newer, or pass options.fetch");
    }
    this.#fetch = f.bind(globalThis);
  }

  /**
   * Run an operation by name with an object of arguments and return the raw JSON result.
   * Prefer the typed methods; this is for operations newer than this library. The client's
   * namespace is not filled in.
   */
  call(operation: string, args: Record<string, unknown> = {}): Promise<Record<string, unknown>> {
    return this.send(operation, args, false) as Promise<Record<string, unknown>>;
  }

  protected async send(operation: string, args: object, namespaced: boolean): Promise<unknown> {
    const body: Record<string, unknown> = {};
    for (const [name, value] of Object.entries(args)) {
      if (value !== undefined && value !== null) body[name] = value;
    }
    if (namespaced && body.namespace === undefined && this.namespace) body.namespace = this.namespace;
    const headers: Record<string, string> = { "Content-Type": "application/json", Accept: "application/json" };
    if (this.#apiKey) headers.Authorization = `Bearer ${this.#apiKey}`;

    let response: Response;
    let text: string;
    try {
      response = await this.#fetch(`${this.url}/v1/${operation}`, {
        method: "POST",
        headers,
        body: JSON.stringify(body),
        // Holdfast never redirects. Following one would resend the API key to wherever it
        // points, so a redirect is reported instead (see below).
        redirect: "manual",
        signal: AbortSignal.timeout(this.#timeoutMs),
      });
      text = await response.text();
    } catch (cause) {
      const reason = cause instanceof Error ? cause.message : String(cause);
      throw new HoldfastError("unavailable", `could not reach Holdfast at ${this.url}: ${reason}`, {}, undefined, { cause });
    }
    if (response.type === "opaqueredirect" || (response.status >= 300 && response.status < 400)) {
      const location = response.headers.get("Location") ?? "an address the browser does not reveal";
      throw new HoldfastError(
        "unavailable",
        `${this.url} answered with a redirect (HTTP ${response.status}) to ${location}; the client does not ` +
          "follow redirects, so that the API key is never sent elsewhere. Set url to the address of the " +
          "Holdfast server itself.",
        {},
        response.status,
      );
    }
    let parsed: unknown;
    try {
      parsed = JSON.parse(text);
    } catch {
      parsed = undefined;
    }
    if (!response.ok) {
      // Failures are JSON too: {"error": {"code", "message", "details"}}.
      const error = errorObject(parsed);
      if (error) throw new HoldfastError(error.code, error.message, error.details, response.status);
      throw new HoldfastError("internal", `HTTP ${response.status} without an error object`, {}, response.status);
    }
    if (typeof parsed !== "object" || parsed === null || Array.isArray(parsed)) {
      throw new HoldfastError("internal", `${operation} did not answer with a JSON object`, {}, response.status);
    }
    return parsed;
  }

  /**
   * Read a state document, change it with fn, and write it back safely.
   *
   * fn receives the current value (undefined if the document does not exist) and returns the
   * new one. The write carries the version that was read as if_version, so it succeeds only if
   * nobody wrote in between; on a version_conflict the document is read again and fn called
   * again. fn may therefore run more than once and should only compute the new value.
   *
   * @returns The document as written.
   */
  async updateState<T = unknown>(
    collection: string,
    key: string,
    fn: (current: T | undefined) => T | Promise<T>,
    options: UpdateStateOptions = {},
  ): Promise<StateDoc> {
    const { namespace, attempts = 10 } = options;
    for (let i = 0; i < attempts; i++) {
      let value: T | undefined;
      let version = 0; // if_version 0 means "must not exist yet"
      try {
        const { document } = await this.stateGet({ collection, key, namespace });
        value = document.value as T;
        version = document.version;
      } catch (error) {
        if (!(error instanceof HoldfastError) || error.code !== "not_found") throw error;
      }
      try {
        const next = await fn(value);
        const { document } = await this.statePut({ collection, key, value: next, if_version: version, namespace });
        return document;
      } catch (error) {
        if (!(error instanceof HoldfastError) || error.code !== "version_conflict") throw error;
      }
    }
    throw new HoldfastError(
      "version_conflict",
      `${collection}/${key} kept changing while it was being updated; gave up after ${attempts} attempts`,
    );
  }
}
