package utils

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestReadURLsFromFilePreservesQueryAndFragmentSlashes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "urls.txt")
	input := "https://example.com/file/?token=/\n" +
		"https://example.com/file?token=/\n" +
		"https://example.com/file?token=\n" +
		"https://example.com/file#part/\n" +
		"https://example.com/file#part\n"
	if err := os.WriteFile(path, []byte(input), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := ReadURLsFromFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"https://example.com/file/?token=/",
		"https://example.com/file?token=",
		"https://example.com/file#part/",
		"https://example.com/file#part",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ReadURLsFromFile() = %q, want %q", got, want)
	}
}
