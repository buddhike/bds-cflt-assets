// Typed access to the Launchpad HTTP API. The session lives in an HttpOnly
// cookie, so nothing here can read or store it.

export interface Credentials {
  configured: boolean;
  apiKeyHint?: string;
  updatedAt?: number;
}

export interface User {
  email: string;
  role: 'admin';
  createdAt: number;
  credentials?: Credentials;
}

export type DemoStatus =
  | 'launching'
  | 'running'
  | 'launch_failed'
  | 'updating'
  | 'update_failed'
  | 'tearing_down'
  | 'teardown_failed';

/** The id of the instance that deployments made before instances existed became. */
export const DEFAULT_INSTANCE = 'default';

/** How many instances of one demo may exist. The server enforces it. */
export const MAX_INSTANCES = 5;

/** One deployment of a demo. */
export interface DemoState {
  /** The instance id: `default`, or 6 hex characters. */
  instance: string;
  /** What the person who launched it called it. Empty if nothing. */
  label: string;
  createdAt: number;
  status: DemoStatus;
  url: string;
  error: string;
  logTail?: string;
  launchedBy: string;
  updatedAt: number;
  /** The commit that was applied, or is being applied. */
  ref: string;
  canTearDown: boolean;
  canUpdate: boolean;
  /** A running demo is at an older commit than the one now in the repository. */
  updateAvailable: boolean;
}

export interface Demo {
  id: string;
  name: string;
  description: string;
  /** The Confluent Cloud products the demo shows. Absent from an older server. */
  tags?: string[];
  /** The commit the demo was read at. */
  ref: string;
  /** Whether `ref` was the tip of the main branch when the repository was last read. */
  latest: boolean;
  valid: boolean;
  problems: string[];
  needsConfluent: boolean;
  /** The instance the request named, with its log tail. In a list, the `default` instance, without one. */
  state: DemoState | null;
  /** Every instance of the demo, oldest first, without log tails. */
  instances: DemoState[];
}

export class ApiError extends Error {
  constructor(
    readonly status: number,
    readonly code: string,
    message: string,
  ) {
    super(message);
  }
}

async function call<T>(method: string, path: string, body?: unknown): Promise<T> {
  const res = await fetch(`/api${path}`, {
    method,
    credentials: 'same-origin',
    headers: {'X-Launchpad': '1', ...(body === undefined ? {} : {'Content-Type': 'application/json'})},
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  let data: unknown = null;
  try {
    data = await res.json();
  } catch {
    // An empty or non-JSON body is reported by status below.
  }
  if (!res.ok) {
    const e = (data as {error?: {code?: string; message?: string}} | null)?.error;
    throw new ApiError(res.status, e?.code ?? 'error', e?.message ?? `The request failed (${res.status})`);
  }
  return data as T;
}

const instancePath = (id: string, instance: string) =>
  `/demos/${encodeURIComponent(id)}/instances/${encodeURIComponent(instance)}`;

export const api = {
  me: () => call<User>('GET', '/me'),
  /** Always answers that a code was sent, whatever the number is. Only a malformed number is refused. */
  start: (phone: string) => call<{sent: boolean}>('POST', '/auth/start', {phone}),
  verify: (otp: string) => call<{user: User}>('POST', '/auth/verify', {otp}),
  logout: () => call<{ok: boolean}>('POST', '/auth/logout'),
  demos: () => call<{demos: Demo[]}>('GET', '/demos'),
  /** One instance of a demo, with its log. An instance that is not deployed is a 404. */
  instance: (id: string, instance: string) => call<Demo>('GET', instancePath(id, instance)),
  refreshDemos: () => call<{demos: Demo[]}>('POST', '/demos/refresh'),
  /** Launches a new instance, and answers with the demo, whose `state` is the new instance. */
  launch: (id: string, label: string) => call<Demo>('POST', `/demos/${encodeURIComponent(id)}/instances`, {label}),
  retryLaunch: (id: string, instance: string) => call<Demo>('POST', `${instancePath(id, instance)}/launch`),
  update: (id: string, instance: string) => call<Demo>('POST', `${instancePath(id, instance)}/update`),
  teardown: (id: string, instance: string) => call<Demo>('POST', `${instancePath(id, instance)}/teardown`),
  credentials: () => call<Credentials>('GET', '/credentials'),
  saveCredentials: (apiKey: string, apiSecret: string) =>
    call<Credentials>('PUT', '/credentials', {apiKey, apiSecret}),
  deleteCredentials: () => call<Credentials>('DELETE', '/credentials'),
};

export function errorText(err: unknown): string {
  return err instanceof Error ? err.message : String(err);
}

/** A demo's address is whatever its Terraform printed, so only open web addresses. */
export function safeUrl(url: string): string | null {
  return /^https?:\/\/[^\s]+$/i.test(url) ? url : null;
}
