package components

import (
	"strings"
	"testing"

	"charm.land/lipgloss/v2"
)

// Cutting a line in the middle of a double-width character leaves it one cell
// short, so the row must be padded again to keep the right border aligned.
func TestRenderBtopBoxAlignsTruncatedWideCharacters(t *testing.T) {
	for _, width := range []int{20, 21} {
		box := RenderBtopBox("", "", strings.Repeat("\u754c", 40)+"\nplain", width, 4, lipgloss.Color("99"))
		for i, line := range strings.Split(box, "\n") {
			if got := lipgloss.Width(line); got != width {
				t.Errorf("width %d: line %d is %d cells wide", width, i, got)
			}
		}
	}
}
