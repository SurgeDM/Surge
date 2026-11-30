// @vitest-environment happy-dom
/**
 * Regression tests for https://github.com/SurgeDM/Surge/issues/812
 *
 * The active-download details toggle must be keyboard accessible: a native
 * <button> gives Enter/Space activation, exposes aria-expanded, and carries an
 * accessible name identifying the download. Action buttons inside the details
 * region must remain independently operable.
 */

import { describe, expect, it } from 'vitest';
import { render } from 'solid-js/web';
import DownloadItem from '../entrypoints/popup/components/DownloadItem';
import type { DownloadStatus } from '../entrypoints/popup/store/types';

function makeDownload(overrides: Partial<DownloadStatus> = {}): DownloadStatus {
  return {
    id: 'dl-1',
    url: 'https://example.com/file.zip',
    filename: 'file.zip',
    total_size: 1024,
    downloaded: 512,
    progress: 50,
    speed: 1.5,
    status: 'downloading',
    eta: 30,
    connections: 4,
    added_at: 1700000000,
    time_taken: 0,
    avg_speed: 0,
    ...overrides,
  };
}

function renderItem(dl: DownloadStatus = makeDownload()) {
  const host = document.createElement('div');
  document.body.appendChild(host);
  const dispose = render(() => DownloadItem({ download: () => dl }), host);
  return { host, dispose };
}

describe('DownloadItem details toggle (issue #812)', () => {
  it('renders the toggle as a native button with an accessible name', () => {
    const { host, dispose } = renderItem(makeDownload({ filename: 'report-final.pdf' }));
    const header = host.querySelector('.download-header') as HTMLElement;
    expect(header).not.toBeNull();
    expect(header.tagName).toBe('BUTTON');
    expect(header.getAttribute('type')).toBe('button');
    expect(header.getAttribute('aria-label')).toContain('report-final.pdf');
    dispose();
  });

  it('exposes collapsed state via aria-expanded and toggles on click', () => {
    const { host, dispose } = renderItem();
    const header = host.querySelector('.download-header') as HTMLButtonElement;
    const item = host.querySelector('.download-item') as HTMLElement;
    expect(header.getAttribute('aria-expanded')).toBe('false');
    expect(item.classList.contains('expanded')).toBe(false);

    header.click();
    expect(header.getAttribute('aria-expanded')).toBe('true');
    expect(item.classList.contains('expanded')).toBe(true);

    header.click();
    expect(header.getAttribute('aria-expanded')).toBe('false');
    dispose();
  });

  it('keeps download action buttons as independent buttons outside the toggle', () => {
    const { host, dispose } = renderItem();
    const header = host.querySelector('.download-header') as HTMLElement;
    const actions = host.querySelectorAll('.download-details .action-btn');
    expect(actions.length).toBeGreaterThan(0);
    actions.forEach((btn) => {
      expect((btn as HTMLElement).tagName).toBe('BUTTON');
      expect(btn.closest('.download-header')).toBeNull();
    });
    // header contains no nested interactive elements
    expect(header.querySelector('button')).toBeNull();
    dispose();
  });
});
