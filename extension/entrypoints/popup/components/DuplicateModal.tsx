import { createSignal, onMount, onCleanup } from 'solid-js';

export default function DuplicateModal() {
  let dialog!: HTMLDialogElement;
  let skip!: HTMLButtonElement;
  let confirm!: HTMLButtonElement;
  let previousFocus: HTMLElement | null = null;
  const [filename, setFilename] = createSignal('');
  const [pendingId, setPendingId] = createSignal('');

  const closeAndSend = async (type: 'confirmDuplicate' | 'skipDuplicate') => {
    const id = pendingId();
    dialog.close();
    previousFocus?.focus();
    previousFocus = null;
    setPendingId('');
    if (id) {
      await browser.runtime.sendMessage({ type, id });
    }
  };

  const handleConfirm = async () => { await closeAndSend('confirmDuplicate'); };
  const handleSkip = async () => { await closeAndSend('skipDuplicate'); };

  const showPrompt = (id: string, name: string) => {
    setPendingId(id);
    setFilename(name);
    if (!dialog.open) {
      previousFocus = document.activeElement instanceof HTMLElement ? document.activeElement : null;
      dialog.showModal();
    }
    skip.focus();
  };

  const onPrompt = (msg: { type: string; id: string; filename: string }) => {
    if (msg.type === 'promptDuplicate') showPrompt(msg.id, msg.filename);
  };

  const onKey = (e: KeyboardEvent) => {
    if (e.key === 'Escape') {
      e.preventDefault();
      void handleSkip();
    } else if (e.key === 'Tab') {
      // The two actions are the only tab stops. Keep focus out of browser chrome.
      e.preventDefault();
      (document.activeElement === skip ? confirm : skip).focus();
    }
  };

  onMount(async () => {
    browser.runtime.onMessage.addListener(onPrompt);
    const res = await browser.runtime.sendMessage({ type: 'getPendingDuplicates' })
      .catch(() => null) as { duplicates?: { id: string; filename: string }[] } | null;
    const first = res?.duplicates?.[0];
    if (first && !dialog.open && dialog.isConnected) showPrompt(first.id, first.filename);
  });

  onCleanup(() => {
    browser.runtime.onMessage.removeListener(onPrompt);
    if (dialog.open) dialog.close();
  });

  return (
    <dialog
      ref={el => { dialog = el; }}
      class="modal-overlay"
      id="duplicateModal"
      role="dialog"
      aria-modal="true"
      aria-labelledby="duplicateTitle"
      aria-describedby="duplicateMessage duplicateFilename"
      onKeyDown={onKey}
      onCancel={(event) => { event.preventDefault(); void handleSkip(); }}
    >
      <div class="modal-container">
        <div class="modal-icon">&#x26A0;&#xFE0F;</div>
        <h2 id="duplicateTitle" class="modal-title">Duplicate Download</h2>
        <p id="duplicateMessage" class="modal-message">This file is already being downloaded:</p>
        <p class="modal-filename" id="duplicateFilename">{filename()}</p>
        <div class="modal-actions">
          <button ref={el => { skip = el; }} class="modal-btn modal-btn-secondary" id="duplicateSkip" onClick={handleSkip}>Skip</button>
          <button ref={el => { confirm = el; }} class="modal-btn modal-btn-primary" id="duplicateConfirm" onClick={handleConfirm}>Download Anyway</button>
        </div>
      </div>
    </dialog>
  );
}
