import type { Remote, Virtual, Artifact, OverviewStats, RemoteStatRow, FileStatRow, BandwidthStatRow, HealthStatus, VersionInfo, ProbeResult, GitHubApp, GitHubAppManifestStart, GitHubAppManifestConverted } from './types';

const BASE = '';

const TOKEN_KEY = 'artifactapi.token';

// Stopgap until the UI has its own login: a pasted global API write token
// lives in sessionStorage so it survives the GitHub redirects of the manifest flow.
export function getToken(): string {
  try {
    return sessionStorage.getItem(TOKEN_KEY) ?? '';
  } catch {
    return '';
  }
}

export function setToken(token: string) {
  try {
    if (token) sessionStorage.setItem(TOKEN_KEY, token);
    else sessionStorage.removeItem(TOKEN_KEY);
  } catch {
    // storage unavailable: the token only lasts for this page
  }
}

export function clearToken() {
  setToken('');
}

// The global write token is sent on every same-origin API write; reads never need it.
function authHeader(path: string, method: string): Record<string, string> {
  if (method === 'GET' || method === 'HEAD' || !path.startsWith('/api/v2/')) return {};
  const token = getToken();
  return token ? { Authorization: `Bearer ${token}` } : {};
}

export class APIError extends Error {
  status: number;
  constructor(status: number, message: string) {
    super(message);
    this.status = status;
  }
}

// The API could not be reached at all: network failure, a timeout or an ingress 5xx page.
export class UnreachableError extends Error {
  constructor(message: string) {
    super(message);
    this.name = 'UnreachableError';
  }
}

export function isUnreachable(e: unknown): boolean {
  return e instanceof UnreachableError;
}

// `false` only means a request looked unreachable; the health probe decides whether the API is down.
type ReachabilityListener = (reachable: boolean) => void;
const reachabilityListeners = new Set<ReachabilityListener>();

export function onReachability(fn: ReachabilityListener): () => void {
  reachabilityListeners.add(fn);
  return () => reachabilityListeners.delete(fn);
}

function report(reachable: boolean) {
  reachabilityListeners.forEach((fn) => fn(reachable));
}

const GATEWAY_STATUSES = new Set([502, 503, 504]);

const SESSION_EXPIRED = '401: session expired, reload the page to sign in again';

function contentType(resp: Response): string {
  return (resp.headers.get('Content-Type') ?? '').toLowerCase();
}

function isHTML(resp: Response): boolean {
  return contentType(resp).includes('text/html');
}

function isAbort(e: unknown): boolean {
  return e instanceof DOMException && e.name === 'AbortError';
}

function isTimeout(e: unknown): boolean {
  return e instanceof DOMException && e.name === 'TimeoutError';
}

// A body read that times out means the API stalled mid-response; a caller abort propagates as-is.
function bodyReadError(e: unknown): Error | null {
  if (isAbort(e)) return e as Error;
  if (isTimeout(e)) {
    report(false);
    return new UnreachableError('response timed out');
  }
  if (e instanceof TypeError) {
    report(false);
    return new UnreachableError(`connection lost: ${e.message}`);
  }
  return null;
}

async function fetchJSON<T>(path: string, init?: RequestInit): Promise<T> {
  let resp: Response;
  try {
    resp = await fetch(`${BASE}${path}`, {
      redirect: 'manual',
      ...init,
      headers: {
        'Content-Type': 'application/json',
        ...authHeader(path, (init?.method ?? 'GET').toUpperCase()),
        ...init?.headers,
      },
    });
  } catch (e) {
    if (isAbort(e)) throw e;
    report(false);
    throw new UnreachableError(isTimeout(e) ? 'request timed out' : e instanceof Error ? e.message : 'network error');
  }
  // An auth proxy redirecting to (or serving) its login page means the session expired, not that the API is down.
  if (resp.type === 'opaqueredirect') {
    report(true);
    throw new APIError(401, SESSION_EXPIRED);
  }
  if (!resp.ok) {
    // Ingress error pages are HTML or untyped; the API's own errors are text/plain or JSON.
    if (GATEWAY_STATUSES.has(resp.status) && (isHTML(resp) || !contentType(resp))) {
      report(false);
      throw new UnreachableError(`${resp.status} from gateway`);
    }
    report(true);
    if ((resp.status === 401 || resp.status === 403) && isHTML(resp)) {
      throw new APIError(401, SESSION_EXPIRED);
    }
    let text: string;
    try {
      text = (await resp.text()).trim();
    } catch (e) {
      throw bodyReadError(e) ?? new APIError(resp.status, `${resp.status}: unreadable response`);
    }
    throw new APIError(resp.status, `${resp.status}: ${text}`);
  }
  report(true);
  if (resp.status === 204) return undefined as T;
  if (isHTML(resp)) throw new APIError(401, SESSION_EXPIRED);
  try {
    return await resp.json();
  } catch (e) {
    throw bodyReadError(e) ?? new APIError(resp.status, `${resp.status}: invalid JSON response`);
  }
}

export const api = {
  health: (signal?: AbortSignal) => fetchJSON<HealthStatus>('/api/v2/health', { signal }),
  version: () => fetchJSON<VersionInfo>('/version'),
  stats: () => fetchJSON<OverviewStats>('/api/v2/stats'),
  topRemotes: () => fetchJSON<RemoteStatRow[]>('/api/v2/stats/top-remotes'),
  topFilesByHits: () => fetchJSON<FileStatRow[]>('/api/v2/stats/top-files-by-hits'),
  topFilesByBandwidth: () => fetchJSON<BandwidthStatRow[]>('/api/v2/stats/top-files-by-bandwidth'),

  listRemotes: () => fetchJSON<Remote[]>('/api/v2/remotes'),
  getRemote: (name: string) => fetchJSON<Remote>(`/api/v2/remotes/${name}`),

  listVirtuals: () => fetchJSON<Virtual[]>('/api/v2/virtuals'),
  getVirtual: (name: string) => fetchJSON<Virtual>(`/api/v2/virtuals/${name}`),

  listObjects: (remote: string, page = 1, perPage = 50) =>
    fetchJSON<Artifact[]>(`/api/v2/remotes/${remote}/objects?page=${page}&per_page=${perPage}`),

  evictObject: (remote: string, path: string) =>
    fetchJSON<void>(`/api/v2/remotes/${remote}/objects/${path}`, { method: 'DELETE' }),

  listLocalObjects: (name: string, page = 1, perPage = 50) =>
    fetchJSON<Artifact[]>(`/api/v2/locals/${name}/objects?page=${page}&per_page=${perPage}`),

  evictLocalObject: (name: string, path: string) =>
    fetchJSON<void>(`/api/v2/locals/${name}/objects/${path}`, { method: 'DELETE' }),

  flushRemoteCache: (remote: string) =>
    fetchJSON<void>(`/api/v2/remotes/${remote}/cache`, { method: 'DELETE' }),

  listGitHubApps: () => fetchJSON<GitHubApp[]>('/api/v2/github-apps'),

  startGitHubAppManifest: (body: { name: string; owner: string; github_host: string; github_app_name: string }) =>
    fetchJSON<GitHubAppManifestStart>('/api/v2/github-apps/manifest', {
      method: 'POST',
      body: JSON.stringify(body),
    }),

  convertGitHubAppManifest: (code: string, state: string) =>
    fetchJSON<GitHubAppManifestConverted>('/api/v2/github-apps/manifest/convert', {
      method: 'POST',
      body: JSON.stringify({ code, state }),
    }),

  githubAppInstallURL: (name: string) =>
    fetchJSON<GitHubAppManifestConverted>(`/api/v2/github-apps/${encodeURIComponent(name)}/install-url`, { method: 'POST' }),

  githubAppInstalled: (installationID: number, state: string) =>
    fetchJSON<GitHubApp>('/api/v2/github-apps/manifest/installed', {
      method: 'POST',
      body: JSON.stringify({ installation_id: installationID, state }),
    }),

  probe: (remote: string, path: string) =>
    fetchJSON<ProbeResult>('/api/v2/probe', {
      method: 'POST',
      body: JSON.stringify({ remote, path }),
    }),
};
