// @vitest-environment happy-dom
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { render } from 'solid-js/web';
import DuplicateModal from '../entrypoints/popup/components/DuplicateModal';

const duplicate = { id: '42', filename: 'report.pdf' };
const sendMessage = vi.fn();
const addListener = vi.fn();
let dispose: () => void;
let opener: HTMLButtonElement;

beforeEach(() => {
  vi.stubGlobal('browser', {
    runtime: { sendMessage, onMessage: { addListener, removeListener: vi.fn() } },
  });
  opener = document.createElement('button');
  document.body.append(opener);
  opener.focus();
});

afterEach(() => {
  dispose();
  document.body.replaceChildren();
  vi.unstubAllGlobals();
  vi.clearAllMocks();
});

function mount(pending = false) {
  sendMessage.mockResolvedValue({ duplicates: pending ? [duplicate] : [] });
  const root = document.createElement('div');
  document.body.append(root);
  dispose = render(DuplicateModal, root);
  return () => addListener.mock.calls[0][0]({ type: 'promptDuplicate', ...duplicate });
}

function press(key: string, shiftKey = false) {
  document.activeElement!.dispatchEvent(new KeyboardEvent('keydown', {
    key, shiftKey, bubbles: true, cancelable: true,
  }));
}

describe('duplicate download prompt', () => {
  it('names and describes the dialog and keeps Tab in its two actions', () => {
    const prompt = mount();
    expect(document.activeElement).toBe(opener);
    prompt();
    const skip = document.getElementById('duplicateSkip');
    const confirm = document.getElementById('duplicateConfirm');
    expect(document.activeElement).toBe(skip);
    const dialog = document.querySelector('[role="dialog"]')!;
    expect(dialog.getAttribute('aria-modal')).toBe('true');
    const text = (attr: string) => dialog.getAttribute(attr)!.split(' ')
      .map(id => document.getElementById(id)!.textContent).join(' ');
    expect(text('aria-labelledby')).toBe('Duplicate Download');
    expect(text('aria-describedby')).toContain(duplicate.filename);
    press('Tab', true);
    expect(document.activeElement).toBe(confirm);
    press('Tab');
    expect(document.activeElement).toBe(skip);
    press('Escape');
    expect(document.activeElement).toBe(opener);
    expect(sendMessage).toHaveBeenLastCalledWith({ type: 'skipDuplicate', id: '42' });
    press('Escape');
    expect(sendMessage).toHaveBeenCalledTimes(2);
  });

  it.each([
    ['duplicateSkip', 'skipDuplicate'],
    ['duplicateConfirm', 'confirmDuplicate'],
  ])('restores focus after %s on a pending duplicate', async (button, type) => {
    mount(true);
    await vi.waitFor(() => expect(document.activeElement?.id).toBe('duplicateSkip'));
    document.getElementById(button)!.click();
    expect(document.activeElement).toBe(opener);
    expect(sendMessage).toHaveBeenLastCalledWith({ type, id: '42' });
  });
});
