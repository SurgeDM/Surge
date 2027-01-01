import { afterEach, describe, expect, it, vi } from 'vitest';
import {
  buildPortScanCandidates,
  buildDownloadRequestBody,
  buildEventStreamHeaders,
  coerceStoredBoolean,
  extractPathInfo,
  filenameHintForSurge,
  filterPendingDuplicates,
  findReachableCandidate,
  openEventStream,
  queueDuplicateDownload,
  resolveInterceptEnabled,
  updateDownloadBadge,
} from '../lib/background-logic';

describe('background logic', () => {
  afterEach(() => {
    vi.restoreAllMocks();
  });

  it('coerces stored booleans from extension storage values', () => {
    expect(coerceStoredBoolean(true)).toBe(true);
    expect(coerceStoredBoolean(false)).toBe(false);
    expect(coerceStoredBoolean('true')).toBe(true);
    expect(coerceStoredBoolean('false')).toBe(false);
    expect(coerceStoredBoolean(undefined)).toBeUndefined();
    expect(resolveInterceptEnabled(undefined)).toBe(true);
    expect(resolveInterceptEnabled(false)).toBe(false);
  });

  it('includes auth when building SSE headers', () => {
    expect(buildEventStreamHeaders('secret-token')).toEqual({
      Accept: 'text/event-stream',
      'Cache-Control': 'no-cache',
      Authorization: 'Bearer secret-token',
    });

    expect(buildEventStreamHeaders(null)).toEqual({
      Accept: 'text/event-stream',
      'Cache-Control': 'no-cache',
    });
  });

  it('builds download request bodies with optional skip approval', () => {
    expect(buildDownloadRequestBody({
      url: 'https://example.com/file.zip',
      filename: 'file.zip',
      directory: '/downloads',
      headers: { Cookie: 'a=b' },
      skipApproval: true,
    })).toEqual({
      url: 'https://example.com/file.zip',
      filename: 'file.zip',
      path: '/downloads',
      headers: { Cookie: 'a=b' },
      skip_approval: true,
      skip_duplicate_warning: undefined,
    });

    expect(buildDownloadRequestBody({
      url: 'https://example.com/file.zip',
      filename: 'file.zip',
      directory: '',
      headers: {},
    })).toEqual({
      url: 'https://example.com/file.zip',
      filename: 'file.zip',
      headers: undefined,
      skip_approval: undefined,
      skip_duplicate_warning: undefined,
    });

    expect(buildDownloadRequestBody({
      url: 'https://example.com/file.zip',
      filename: '',
      directory: '',
      headers: {},
      skipDuplicateWarning: true,
    })).toMatchObject({ skip_duplicate_warning: true, skip_approval: undefined });
  });

  it('prioritizes preferred URLs when building port scan candidates', () => {
    expect(buildPortScanCandidates(1700, 3, ['http://127.0.0.1:1702', 'http://127.0.0.1:1701']))
      .toEqual([
        'http://127.0.0.1:1702',
        'http://127.0.0.1:1701',
        'http://127.0.0.1:1700',
      ]);
  });

  it('finds a reachable candidate without waiting for the full list', async () => {
    const probe = vi.fn(async (candidate: string) => {
      if (candidate === 'http://127.0.0.1:1703') {
        await new Promise((resolve) => setTimeout(resolve, 10));
        return true;
      }

      await new Promise((resolve) => setTimeout(resolve, 50));
      return false;
    });

    const match = await findReachableCandidate([
      'http://127.0.0.1:1700',
      'http://127.0.0.1:1701',
      'http://127.0.0.1:1702',
      'http://127.0.0.1:1703',
    ], probe, 4);

    expect(match).toBe('http://127.0.0.1:1703');
  });

  it('updates the badge when queueing a duplicate download', async () => {
    const pendingDuplicates = new Map();
    const persistPendingDuplicates = vi.fn().mockResolvedValue(undefined);
    const updateBadge = vi.fn();
    const openPopup = vi.fn().mockResolvedValue(undefined);
    const sendPrompt = vi.fn().mockResolvedValue(undefined);

    await queueDuplicateDownload({
      pendingDuplicates,
      pendingId: 'dup_1',
      url: 'https://example.com/file.zip',
      filename: 'file.zip',
      browserFilename: 'renamed.zip',
      directory: '/downloads',
      headers: { 'X-Download-Token': 'snapshot' },
      persistPendingDuplicates,
      updateBadge,
      openPopup,
      sendPrompt,
      now: () => 1234,
    });

    expect([...pendingDuplicates]).toEqual([[
      'dup_1',
      {
        url: 'https://example.com/file.zip',
        filename: 'file.zip',
        browserFilename: 'renamed.zip',
        directory: '/downloads',
        headers: { 'X-Download-Token': 'snapshot' },
        timestamp: 1234,
      },
    ]]);
    expect(persistPendingDuplicates).toHaveBeenCalledOnce();
    expect(updateBadge).toHaveBeenCalledOnce();
    expect(openPopup).toHaveBeenCalledOnce();
    expect(sendPrompt).toHaveBeenCalledWith({
      type: 'promptDuplicate',
      id: 'dup_1',
      filename: 'file.zip',
    });
  });

  it('opens the SSE stream with the expected headers', async () => {
    const fetchImpl = vi.fn().mockResolvedValue(new Response('ok', { status: 200 }));
    const controller = new AbortController();

    await openEventStream('http://127.0.0.1:1700', 'token-123', controller.signal, fetchImpl);

    expect(fetchImpl).toHaveBeenCalledWith('http://127.0.0.1:1700/events', {
      headers: {
        Accept: 'text/event-stream',
        'Cache-Control': 'no-cache',
        Authorization: 'Bearer token-123',
      },
      signal: controller.signal,
    });
  });

  it('filters expired pending duplicates during rehydration', () => {
    expect(filterPendingDuplicates([
      ['dup_1', { url: 'a', filename: 'a', directory: '', headers: {}, timestamp: 50 }],
      ['dup_2', { url: 'b', filename: 'b', directory: '', headers: {}, timestamp: 150 }],
    ], 200, 100)).toEqual([
      ['dup_2', { url: 'b', filename: 'b', directory: '', headers: {}, timestamp: 150 }],
    ]);
  });

  it('extracts filename and directory across path styles', () => {
    expect(extractPathInfo({ filename: 'C:\\Users\\me\\file.zip' })).toEqual({
      filename: 'file.zip',
      directory: 'C:/Users/me',
    });
    expect(extractPathInfo({ filename: '/home/me/file.zip' })).toEqual({
      filename: 'file.zip',
      directory: '/home/me',
    });
    expect(extractPathInfo({ filename: 'downloads/file with spaces.zip' })).toEqual({
      filename: 'file with spaces.zip',
      directory: 'downloads',
    });
    expect(extractPathInfo({ filename: 'plain.txt' })).toEqual({
      filename: 'plain.txt',
      directory: '',
    });
  });

  it('drops filename hints that the Surge server would reject', () => {
    expect(filenameHintForSurge('renamed.zip')).toBe('renamed.zip');
    expect(filenameHintForSurge('report v1.2.pdf')).toBe('report v1.2.pdf');
    expect(filenameHintForSurge('')).toBe('');
    for (const rejected of ['report..pdf', '..', '.', 'a:b.zip', 'a/b.zip', 'a\\b.zip', 'a\u0000b.zip']) {
      expect(filenameHintForSurge(rejected)).toBe('');
    }
  });

  it('drops Windows device names, with or without an extension', () => {
    for (const rejected of [
      'CON', 'con', 'PRN', 'AUX', 'NUL', 'COM1', 'lpt9', 'COM\u00b9', 'LPT\u00b3', 'CONIN$', 'conout$', 'AUX ', 'NUL.', 'CON. ',
      'con.txt', 'aux.js', 'nul.txt', 'CON.zip', 'com1.bin', 'PRN.pdf', 'con .txt', 'nul.tar.gz',
    ]) {
      expect(filenameHintForSurge(rejected)).toBe('');
    }
    for (const accepted of ['COM0', 'COM10', 'LPT10', 'CLOCK$', 'console.log', 'nullable.txt', 'conx.txt', 'auxiliary.js']) {
      expect(filenameHintForSurge(accepted)).toBe(accepted);
    }
  });
});


describe('download badge', () => {
  it('shows active downloads in blue, pending duplicates in red, and clears at zero', () => {
    const setBadgeText = vi.fn();
    const setBadgeBackgroundColor = vi.fn();
    const api = { setBadgeText, setBadgeBackgroundColor };

    updateDownloadBadge(api, 2, 1);
    expect(setBadgeText).toHaveBeenLastCalledWith({ text: '2' });
    expect(setBadgeBackgroundColor).toHaveBeenLastCalledWith({ color: '#2563EB' });

    updateDownloadBadge(api, 0, 1);
    expect(setBadgeText).toHaveBeenLastCalledWith({ text: '1' });
    expect(setBadgeBackgroundColor).toHaveBeenLastCalledWith({ color: '#FF0000' });

    updateDownloadBadge(api, 0, 0);
    expect(setBadgeText).toHaveBeenLastCalledWith({ text: '' });
    expect(setBadgeBackgroundColor).toHaveBeenCalledTimes(2);
  });

  it('does nothing when the browser has no action API', () => {
    expect(() => updateDownloadBadge(undefined, 1, 0)).not.toThrow();
  });
});
