import { createSignal, onMount, onCleanup } from 'solid-js';

export default function DuplicateModal() {
  const [visible, setVisible] = createSignal(false);
  const [filename, setFilename] = createSignal('');
  const [mergeId, setMergeId] = createSignal<string>();
  const [error, setError] = createSignal('');
  const [busy, setBusy] = createSignal(false);
  const [pendingId, setPendingId] = createSignal('');

  const closeAndSend = async (type: 'confirmDuplicate' | 'skipDuplicate') => {
    const id = pendingId();
    setVisible(false);
    setPendingId('');
    if (id) {
      await browser.runtime.sendMessage({ type, id });
    }
  };

  const handleMerge = async () => {
    const id = pendingId();
    setBusy(true);
    setError('');
    try {
      const result = await browser.runtime.sendMessage({ type: 'mergeDuplicate', id });
      if (pendingId() !== id) return;
      if (result?.success) {
        setVisible(false);
        setPendingId('');
      } else {
        setError(result?.error || 'Could not add the mirror');
      }
    } catch {
      if (pendingId() === id) setError('Could not add the mirror');
    } finally {
      setBusy(false);
    }
  };

  const handleConfirm = async () => { await closeAndSend('confirmDuplicate'); };
  const handleSkip = async () => { await closeAndSend('skipDuplicate'); };

  // eslint-disable-next-line @typescript-eslint/no-explicit-any
  const onPrompt = (msg: any) => {
    if (msg.type === 'promptDuplicate') {
      setPendingId(msg.id);
      setFilename(msg.filename);
      setMergeId(msg.mergeId);
      setError('');
      setVisible(true);
    }
  };

  const onKey = (e: KeyboardEvent) => {
    if (e.key === 'Escape' && visible() && !busy()) handleSkip();
  };

  onMount(async () => {
    browser.runtime.onMessage.addListener(onPrompt);
    document.addEventListener('keydown', onKey);
    const res = await browser.runtime.sendMessage({ type: 'getPendingDuplicates' })
      .catch(() => null) as { duplicates?: { id: string; filename: string; mergeId?: string }[] } | null;
    const first = res?.duplicates?.[0];
    if (first) { setPendingId(first.id); setFilename(first.filename); setMergeId(first.mergeId); setVisible(true); }
  });

  onCleanup(() => {
    browser.runtime.onMessage.removeListener(onPrompt);
    document.removeEventListener('keydown', onKey);
  });

  return (
    <div class={`modal-overlay${visible() ? '' : ' hidden'}`} id="duplicateModal">
      <div class="modal-container">
        <div class="modal-icon">&#x26A0;&#xFE0F;</div>
        <h2 class="modal-title">Duplicate Download</h2>
        <p class="modal-message">A download with this URL or filename already exists.</p>
        <p class="modal-filename" id="duplicateFilename">{filename()}</p>
        <p class="modal-message">
          {mergeId()
            ? 'Merge adds this link to a paused download or replaces the primary link on an errored download. Both links must serve the same file.'
            : 'Merge needs one matching paused or errored download. For a paused download, use a different link to the same file.'}
        </p>
        {error() && <p class="modal-message" role="alert">{error()}</p>}
        <div class="modal-actions">
          <button class="modal-btn modal-btn-secondary" disabled={busy() || !mergeId()} onClick={handleMerge}>{busy() ? 'Checking…' : 'Merge'}</button>
          <button class="modal-btn modal-btn-secondary" id="duplicateSkip" disabled={busy()} onClick={handleSkip}>Skip</button>
          <button class="modal-btn modal-btn-primary" id="duplicateConfirm" disabled={busy()} onClick={handleConfirm}>Download Anyway</button>
        </div>
      </div>
    </div>
  );
}
