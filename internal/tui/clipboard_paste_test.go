package tui

import (
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/SurgeDM/Surge/internal/config"
)

func TestDashboardPasteIgnoresUnrelatedText(t *testing.T) {
	m := RootModel{
		state:    DashboardState,
		inputs:   newInputModels(),
		Settings: config.DefaultSettings(),
	}
	const previousURL = "https://example.com/previous.zip"
	m.inputs[0].SetValue(previousURL)

	updated, cmd := m.updatePaste(tea.PasteMsg{Content: "unrelated text"})
	got := updated.(RootModel)
	if cmd != nil || got.state != DashboardState || got.inputs[0].Value() != previousURL {
		t.Fatalf("unexpected paste result: state %v, URL %q", got.state, got.inputs[0].Value())
	}
}

func TestHandleClipboardPaste_StandardURL(t *testing.T) {
	m := RootModel{
		inputs:   newInputModels(),
		Settings: config.DefaultSettings(),
	}

	updated, _ := m.handleClipboardPaste("https://example.com/file.zip")
	m2 := updated.(RootModel)

	if m2.state != InputState {
		t.Fatalf("expected InputState, got %v", m2.state)
	}
	if m2.hideMirrors {
		t.Fatal("expected hideMirrors=false for standard URL")
	}
	if m2.inputs[0].Value() != "https://example.com/file.zip" {
		t.Fatalf("expected url to be set, got %v", m2.inputs[0].Value())
	}
}

func TestHandleClipboardPaste_CurlCommand(t *testing.T) {
	m := RootModel{
		inputs:   newInputModels(),
		Settings: config.DefaultSettings(),
	}

	curlCmd := `curl 'https://example.com/file.zip' -H 'User-Agent: test'`
	updated, _ := m.handleClipboardPaste(curlCmd)
	m2 := updated.(RootModel)

	if m2.state != InputState {
		t.Fatalf("expected InputState, got %v", m2.state)
	}
	if !m2.hideMirrors {
		t.Fatal("expected hideMirrors=true for curl command")
	}
	if m2.inputs[0].Value() != "https://example.com/file.zip" {
		t.Fatalf("expected url to be set, got %v", m2.inputs[0].Value())
	}
	if m2.pendingHeaders == nil || m2.pendingHeaders["User-Agent"] != "test" {
		t.Fatalf("expected headers to be set, got %v", m2.pendingHeaders)
	}
}

func TestHandleClipboardPaste_CancelCurlThenStandardFlow(t *testing.T) {
	m := RootModel{
		inputs:   newInputModels(),
		Settings: config.DefaultSettings(),
	}

	// 1. Paste cURL flow
	curlCmd := `curl 'https://example.com/file.zip' -H 'User-Agent: test'`
	updated, _ := m.handleClipboardPaste(curlCmd)
	m2 := updated.(RootModel)

	if m2.pendingHeaders == nil || m2.pendingHeaders["User-Agent"] != "test" {
		t.Fatalf("expected headers to be set, got %v", m2.pendingHeaders)
	}

	// 2. Standard URL flow
	updated2, _ := m2.handleClipboardPaste("https://example.com/other.zip")
	m3 := updated2.(RootModel)

	if m3.pendingHeaders != nil {
		t.Fatalf("expected headers to be cleared, got %v", m3.pendingHeaders)
	}
}
