export interface PendingDup {
  url: string;
  filename: string;
  // Name the browser gave the download; empty or missing when it gave none.
  browserFilename?: string;
  directory: string;
  timestamp: number;
  headers: Record<string, string>;
}

export function extractPathInfo(downloadItem: { filename?: string }): { filename: string; directory: string } {
  if (!downloadItem.filename) return { filename: '', directory: '' };

  const normalized = downloadItem.filename.replace(/\\/g, '/');
  const parts = normalized.split('/');
  const filename = parts.pop() || '';

  let directory = '';
  if (parts.length > 0) {
    if (/^[A-Za-z]:$/.test(parts[0])) {
      directory = parts.join('/');
    } else if (parts[0] === '') {
      directory = '/' + parts.slice(1).join('/');
    } else {
      directory = parts.join('/');
    }
  }

  return { filename, directory };
}

// Windows device names (CON, NUL, COM1, ...) as the part before the first dot.
// On a Windows server filepath.IsLocal rejects the bare names, and before
// Windows 11 also the names with an extension, like con.txt. The extension does
// not know the server OS, so it does not send these names.
const WINDOWS_DEVICE_NAME = /^(con|prn|aux|nul|com[1-9\u00b9\u00b2\u00b3]|lpt[1-9\u00b9\u00b2\u00b3]|conin\$|conout\$) *(\..*)?$/i;

// The server (validateDownloadRequest in cmd/root_downloads.go) rejects these
// names, and a rejected handoff falls back to the browser. Send no hint for
// them instead, so Surge still takes the download and names it from the probe.
export function filenameHintForSurge(filename: string): string {
  if (filename === '.' || filename.includes('..') || /[/\\:\0]/.test(filename)) return '';
  if (WINDOWS_DEVICE_NAME.test(filename)) return '';
  return filename;
}

export function coerceStoredBoolean(value: unknown): boolean | undefined {
  if (typeof value === 'boolean') return value;
  if (value === 'true') return true;
  if (value === 'false') return false;
  return undefined;
}

export function resolveInterceptEnabled(value: unknown): boolean {
  return coerceStoredBoolean(value) ?? true;
}

export interface DownloadBadgeApi {
  setBadgeText(details: { text: string }): unknown;
  setBadgeBackgroundColor(details: { color: string }): unknown;
}

/** Update the toolbar badge, using the pending count when no download is active. */
export function updateDownloadBadge(
  api: DownloadBadgeApi | null | undefined,
  activeCount: number,
  pendingCount: number,
): void {
  if (!api) return;
  const count = activeCount || pendingCount;
  void api.setBadgeText({ text: count > 0 ? count.toString() : '' });
  if (count > 0) {
    void api.setBadgeBackgroundColor({ color: activeCount > 0 ? '#2563EB' : '#FF0000' });
  }
}

export function buildEventStreamHeaders(authToken: string | null): Record<string, string> {
  return {
    Accept: 'text/event-stream',
    'Cache-Control': 'no-cache',
    ...(authToken ? { Authorization: `Bearer ${authToken}` } : {}),
  };
}

export function buildPortScanCandidates(
  startPort: number,
  portCount: number,
  preferredUrls: Array<string | null | undefined> = [],
  baseHost: string = '127.0.0.1',
): string[] {
  const candidates: string[] = [];
  const seen = new Set<string>();

  const addCandidate = (url: string | null | undefined) => {
    const normalized = typeof url === 'string' ? url.trim() : '';
    if (!normalized || seen.has(normalized)) return;
    seen.add(normalized);
    candidates.push(normalized);
  };

  preferredUrls.forEach(addCandidate);
  for (let port = startPort; port < startPort + portCount; port++) {
    addCandidate(`http://${baseHost}:${port}`);
  }

  return candidates;
}

export async function findReachableCandidate<T extends string>(
  candidates: T[],
  isReachable: (candidate: T) => Promise<boolean>,
  batchSize = 20,
): Promise<T | null> {
  const size = Math.max(1, Math.floor(batchSize));

  for (let index = 0; index < candidates.length; index += size) {
    const batch = candidates.slice(index, index + size);
    const match = await new Promise<T | null>((resolve) => {
      let pending = batch.length;
      let settled = false;

      for (const candidate of batch) {
        void isReachable(candidate)
          .then((reachable) => {
            if (settled) return;

            if (reachable) {
              settled = true;
              resolve(candidate);
              return;
            }

            pending -= 1;
            if (pending === 0) resolve(null);
          })
          .catch(() => {
            if (settled) return;
            pending -= 1;
            if (pending === 0) resolve(null);
          });
      }
    });

    if (match) return match;
  }

  return null;
}

interface DownloadRequestBodyOptions {
  url: string;
  filename: string;
  directory: string;
  headers: Record<string, string>;
  skipApproval?: boolean;
  skipDuplicateWarning?: boolean;
}

export function buildDownloadRequestBody(opts: DownloadRequestBodyOptions): Record<string, unknown> {
  const body: Record<string, unknown> = {
    url: opts.url,
    filename: opts.filename,
    headers: Object.keys(opts.headers).length > 0 ? opts.headers : undefined,
    skip_approval: opts.skipApproval === true ? true : undefined,
    skip_duplicate_warning: opts.skipDuplicateWarning === true ? true : undefined,
  };

  if (opts.directory) body.path = opts.directory;
  return body;
}

export function filterPendingDuplicates(
  entries: [string, PendingDup][],
  now: number = Date.now(),
  ttlMs: number = 60_000,
): [string, PendingDup][] {
  const cutoff = now - ttlMs;
  return entries.filter(([, data]) => data.timestamp >= cutoff);
}

export async function openEventStream(
  baseUrl: string,
  authToken: string | null,
  signal: AbortSignal,
  fetchImpl: typeof fetch = fetch,
): Promise<Response> {
  return fetchImpl(`${baseUrl}/events`, {
    headers: buildEventStreamHeaders(authToken),
    signal,
  });
}

interface QueueDuplicateDownloadOptions {
  pendingDuplicates: Map<string, PendingDup>;
  pendingId: string;
  url: string;
  filename: string;
  browserFilename?: string;
  directory: string;
  headers: Record<string, string>;
  persistPendingDuplicates: () => Promise<unknown>;
  updateBadge: () => void;
  openPopup: () => Promise<void>;
  sendPrompt: (message: { type: 'promptDuplicate'; id: string; filename: string }) => Promise<unknown>;
  cleanupStaleDuplicates?: () => void;
  now?: () => number;
}

export async function queueDuplicateDownload(opts: QueueDuplicateDownloadOptions): Promise<void> {
  const { pendingId } = opts;
  opts.pendingDuplicates.set(pendingId, {
    url: opts.url,
    filename: opts.filename,
    browserFilename: opts.browserFilename ?? '',
    directory: opts.directory,
    headers: { ...opts.headers },
    timestamp: opts.now?.() ?? Date.now(),
  });

  opts.cleanupStaleDuplicates?.();
  await opts.persistPendingDuplicates();
  opts.updateBadge();

  try {
    await opts.openPopup();
  } catch {
    // Ignore popup failures in background contexts where the browser forbids opening it.
  }

  opts.sendPrompt({ type: 'promptDuplicate', id: pendingId, filename: opts.filename }).catch(() => {});
}
