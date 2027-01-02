package tui

import (
	"slices"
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

func TestSubmitClipboardDownload(t *testing.T) {
	const imported = "https://example.org/it's.zip,https://other.example/file"
	const command = `curl "` + imported + `" -H 'Cookie: session=test'`
	for _, tt := range []struct {
		name, paste, edit string
		wantURL           string
		wantMirrors       []string
		wantCookie        string
	}{
		{"quoted curl URL", command, "", imported, nil, "session=test"},
		{"same origin edit", command, "https://example.org:443/new", "https://example.org:443/new", nil, "session=test"},
		{"different origin edit", command, "https://other.example/file", "https://other.example/file", nil, ""},
		{"manual mirrors", "https://example.org/file,https://other.example/file", "", "https://example.org/file", []string{"https://other.example/file"}, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			called := false
			m := RootModel{
				inputs:   newInputModels(),
				Settings: config.DefaultSettings(),
				list:     NewDownloadList(80, 20),
				Service: &updateMockService{addFunc: func(url, _, _ string, mirrors []string, headers map[string]string, _ bool, _ int, _ int64) (string, error) {
					called = true
					if url != tt.wantURL || !slices.Equal(mirrors, tt.wantMirrors) || headers["Cookie"] != tt.wantCookie {
						t.Errorf("submitted URL %q, mirrors %q, cookie %q", url, mirrors, headers["Cookie"])
					}
					return "test-id", nil
				}},
			}
			updated, _ := m.handleClipboardPaste(tt.paste)
			m = updated.(RootModel)
			if m.hideMirrors {
				m.inputs[1].SetValue("https://hidden.example/file")
			}
			if tt.edit != "" {
				m.inputs[0].SetValue(tt.edit)
			}
			m.submitInputForm()
			if !called {
				t.Fatal("expected a download submission")
			}
		})
	}
}
