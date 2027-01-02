// @vitest-environment happy-dom
import { afterEach, describe, expect, it } from 'vitest';
import { render } from 'solid-js/web';
import DownloadItem from '../entrypoints/popup/components/DownloadItem';
import type { DownloadStatus } from '../entrypoints/popup/store/types';

const download: DownloadStatus = {
  id: 'dl-1',
  url: 'https://example.com/sample.zip',
  filename: 'sample.zip',
  total_size: 1000,
  downloaded: 250,
  progress: 25,
  speed: 1.5,
  status: 'downloading',
  eta: 30,
  connections: 4,
  added_at: 1700000000,
  time_taken: 0,
  avg_speed: 0,
};

describe('DownloadItem', () => {
  afterEach(() => {
    document.body.innerHTML = '';
  });

  it('renders a focusable header button that toggles details', () => {
    const dispose = render(() => <DownloadItem download={() => download} />, document.body);
    try {
      const header = document.querySelector('.download-header') as HTMLButtonElement | null;
      const details = document.querySelector('.download-details') as HTMLElement | null;

      expect(header).toBeInstanceOf(HTMLButtonElement);
      expect(header?.type).toBe('button');
      expect(header?.getAttribute('aria-expanded')).toBe('false');
      expect(header?.getAttribute('aria-label')).toBe('Toggle details for sample.zip');
      expect(header?.getAttribute('aria-controls')).toBe(details?.id);
      expect(header?.getAttribute('aria-describedby')).toBe('download-summary-dl-1');
      const summary = document.getElementById('download-summary-dl-1');
      expect(summary?.textContent).toContain('Downloading');
      expect(summary?.textContent).toContain('1.5 MB/s');
      expect(summary?.textContent).toContain('30s');
      expect(summary?.textContent).toContain('25%');
      expect(details?.id).toBe('download-details-dl-1');
      expect(header?.querySelector('button')).toBeNull();
      expect(details?.querySelectorAll('button.action-btn').length).toBeGreaterThan(0);

      header?.focus();
      expect(document.activeElement).toBe(header);

      header?.click();
      expect(header?.getAttribute('aria-expanded')).toBe('true');
      expect(details?.closest('.download-item')?.classList.contains('expanded')).toBe(true);

      header?.click();
      expect(header?.getAttribute('aria-expanded')).toBe('false');
      expect(details?.closest('.download-item')?.classList.contains('expanded')).toBe(false);
    } finally {
      dispose();
    }
  });
});
