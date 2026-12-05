// Typed access to the Launchpad HTTP API. The session lives in an HttpOnly
// cookie, so nothing here can read or store it.

export interface Credentials {
  configured: boolean;
  apiKeyHint?: string;
  updatedAt?: number;
}

/** The admin launches and manages demos. A user, approved by the admin, can only look and open. */
export type Role = 'admin' | 'user';

export interface User {
  email: string;
  role: Role;
  createdAt: number;
  credentials?: Credentials;
}

/** What the email step says about an address. `admin` means the address is the owner's: use the phone. */
export type EmailState = 'admin' | 'pending' | 'denied' | 'code_sent';

export type RequestStatus = 'pending' | 'approved' | 'denied';

/** A person's request for access, as the admin sees it. Times are seconds since the epoch. */
export interface AccessRequest {
  email: string;
  status: RequestStatus;
  requestedAt: number;
  decidedAt: number | null;
}

/** What a demo said to a command. The message is the demo's own, and may be empty. */
export interface ControlResult {
  status: 'applied' | 'noop';
  message: string;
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
  /** Terraform's output. Only the admin gets it, and only on `state` of a single demo or an action. */
  logTail?: string;
  launchedBy: string;
  updatedAt: number;
  /** The commit that was applied, or is being applied. */
  ref: string;
  /** The admin may tear it down. A user may not. */
  canTearDown: boolean;
  /** The admin may update it. A user may not. */
  canUpdate: boolean;
  /** The admin may send it a command: it is running (or its update failed) and Launchpad holds its control hook. */
  canControl: boolean;
  /** Members see and open the instance. An unpublished one is for the admin only. Absent from an older server. */
  published?: boolean;
  /** The admin may publish it: it is running and not yet published. */
  canPublish?: boolean;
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

/** Sent on `window` when any call is refused with 401: the session ended, or access was withdrawn. */
export const SIGNED_OUT = 'launchpad:signed-out';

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
    if (res.status === 401) window.dispatchEvent(new Event(SIGNED_OUT));
    const e = (data as {error?: {code?: string; message?: string}} | null)?.error;
    throw new ApiError(res.status, e?.code ?? 'error', e?.message ?? `The request failed (${res.status})`);
  }
  return data as T;
}

const instancePath = (id: string, instance: string) =>
  `/demos/${encodeURIComponent(id)}/instances/${encodeURIComponent(instance)}`;

/** A command for a running demo. */
export interface ControlCommand {
  code: string;
  body: string;
}

/** The only command Launchpad sends a running demo. The server refuses any other code or body. */
export const STOP_SIMULATIONS: ControlCommand = {code: 'SetSimulatorState', body: 'Stopped'};

export const api = {
  me: () => call<User>('GET', '/me'),
  /** Always answers that a code was sent, whatever the number is. Only a malformed number is refused. */
  start: (phone: string) => call<{sent: boolean}>('POST', '/auth/start', {phone}),
  verify: (otp: string) => call<{user: User}>('POST', '/auth/verify', {otp}),
  /** Asks for access, or for a code if the address was approved. The state says which. */
  emailStart: (email: string) => call<{state: EmailState}>('POST', '/auth/email/start', {email}),
  /** Every failure is a 400 `invalid_code`, so a wrong code cannot be told from an address that is not approved. */
  emailVerify: (email: string, otp: string) => call<{user: User}>('POST', '/auth/email/verify', {email, otp}),
  logout: () => call<{ok: boolean}>('POST', '/auth/logout'),
  demos: () => call<{demos: Demo[]}>('GET', '/demos'),
  /** One instance of a demo, with its log. An instance that is not deployed is a 404. */
  instance: (id: string, instance: string) => call<Demo>('GET', instancePath(id, instance)),
  refreshDemos: () => call<{demos: Demo[]}>('POST', '/demos/refresh'),
  /** Launches a new instance, and answers with the demo, whose `state` is the new instance. */
  launch: (id: string, label: string) => call<Demo>('POST', `/demos/${encodeURIComponent(id)}/instances`, {label}),
  retryLaunch: (id: string, instance: string) => call<Demo>('POST', `${instancePath(id, instance)}/launch`),
  update: (id: string, instance: string) => call<Demo>('POST', `${instancePath(id, instance)}/update`),
  /** Admin only. Shows a running instance to members. */
  publish: (id: string, instance: string) => call<Demo>('POST', `${instancePath(id, instance)}/publish`),
  /** Admin only. Hides the instance from members again. */
  unpublish: (id: string, instance: string) => call<Demo>('POST', `${instancePath(id, instance)}/unpublish`),
  teardown: (id: string, instance: string) => call<Demo>('POST', `${instancePath(id, instance)}/teardown`),
  credentials: () => call<Credentials>('GET', '/credentials'),
  saveCredentials: (apiKey: string, apiSecret: string) =>
    call<Credentials>('PUT', '/credentials', {apiKey, apiSecret}),
  deleteCredentials: () => call<Credentials>('DELETE', '/credentials'),
  /** Admin only. Pending first, then newest first, at most 200. `truncated` says there were more. */
  adminRequests: () => call<{requests: AccessRequest[]; truncated: boolean}>('GET', '/admin/requests'),
  /** Admin only. Approving an address that is approved is harmless. `emailed` is whether the note reached them. */
  approve: (email: string) =>
    call<{email: string; status: RequestStatus; emailed: boolean}>('POST', `/admin/requests/${encodeURIComponent(email)}/approve`),
  /** Admin only. Access ends at the person's next request. */
  deny: (email: string) =>
    call<{email: string; status: RequestStatus}>('POST', `/admin/requests/${encodeURIComponent(email)}/deny`),
  /** Admin only. Sends a command to a running instance. Stopping when nothing runs is `noop`, not an error. */
  control: (id: string, instance: string, command: ControlCommand) =>
    call<ControlResult>('POST', `${instancePath(id, instance)}/control`, command),
};

/**
 * Where a person goes to open an instance: the server answers with a redirect to the demo, with a link that works for
 * 24 hours if the demo checks one. Link to it with target="_blank". Do not use the instance's `url`: for a demo that
 * checks signed links it carries no token.
 */
export function openHref(id: string, instance: string): string {
  return `/api${instancePath(id, instance)}/open`;
}

export function errorText(err: unknown): string {
  return err instanceof Error ? err.message : String(err);
}

/** A demo's address is whatever its Terraform printed, so only open web addresses. */
export function safeUrl(url: string): string | null {
  return /^https?:\/\/[^\s]+$/i.test(url) ? url : null;
}
