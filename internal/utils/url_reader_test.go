package utils

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestReadURLsFromFileStructuredFormats(t *testing.T) {
	const a, b = "https://e.com/a.zip", "https://e.com/b.zip"
	tests := []struct {
		name, file, body string
		want             []string
		wantErr          string
	}{
		{name: "quoted URL with comma", file: "u.csv", body: "\"https://e.com/a,b.zip\",x\n", want: []string{"https://e.com/a,b.zip"}},
		{name: "unquoted URL with comma", file: "u.csv", body: a + "\nhttps://e.com/a,b.zip\n", wantErr: "line 2"},
		{name: "unquoted comma under header", file: "u.csv", body: "name,url\none,https://e.com/a,b.zip\n", wantErr: "line 2"},
		{name: "comma under only column", file: "u.csv", body: "url\nhttps://e.com/a,b.zip\n", want: []string{"https://e.com/a,b.zip"}},
		{name: "blank URL cell", file: "u.csv", body: "name,url\none," + a + "\ntwo,\n", wantErr: "line 3"},
		{name: "blank rows", file: "u.csv", body: "name,url\n,\none," + a + ",\n,,\n", want: []string{a}},
		{name: "line number counts blank lines", file: "u.csv", body: "name,url\n\n\nshort\n", wantErr: "line 4"},
		{name: "headerless row without URL", file: "u.csv", body: "title,href\none," + a + "\ntwo,missing\n", wantErr: "line 3"},
		{name: "plural header", file: "u.csv", body: "URLs\n" + a + "\n", want: []string{a}},
		{name: "column precedence", file: "u.csv", body: "link,url\nhttps://e.com/page," + a + "\n", want: []string{a}},
		{name: "semicolons", file: "u.csv", body: "name;url\none;" + a + "\n", want: []string{a}},
		{name: "headerless semicolons", file: "u.csv", body: "one;" + a + "\ntwo;" + b + "\n", want: []string{a, b}},
		{name: "tabs", file: "u.csv", body: "name\turl\none\t" + a + "\n", want: []string{a}},
		{name: "semicolon in plain URL", file: "u.csv", body: "https://e.com/a;b.zip\n", want: []string{"https://e.com/a;b.zip"}},
		{name: "comments", file: "u.csv", body: "# my list, part 1\n" + a + "\n# " + b + "\n", want: []string{a}},
		{name: "comment before header", file: "u.csv", body: "# my list\nname,url\n#1," + a + "\n", want: []string{a}},
		{name: "several URLs on a line", file: "u.csv", body: a + " " + b + "\n", want: []string{a, b}},

		{name: "URL and list", file: "u.json", body: `{"url":"https://e.com/page","downloads":["` + a + `","` + b + `"]}`, want: []string{"https://e.com/page", a, b}},
		{name: "download count", file: "u.json", body: `{"url":"` + a + `","downloads":12}`, want: []string{a}},
		{name: "entry without URL", file: "u.json", body: `[{"url":"` + a + `"},{"href":"` + b + `"}]`, wantErr: "entry 2"},
		{name: "nested entry without URL", file: "u.json", body: `{"urls":["` + a + `",null]}`, wantErr: "urls: JSON entry 2"},
		{name: "entry with list", file: "u.json", body: `[{"name":"x","urls":["` + a + `"]}]`, want: []string{a}},
		{name: "entry URL wins over its links", file: "u.json", body: `[{"url":"` + a + `","links":["` + b + `"]}]`, want: []string{a}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), tt.file)
			if err := os.WriteFile(path, []byte(tt.body), 0o644); err != nil {
				t.Fatal(err)
			}
			got, err := ReadURLsFromFile(path)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("got %q, %v; want an error containing %q", got, err, tt.wantErr)
				}
				return
			}
			if err != nil || !slices.Equal(got, tt.want) {
				t.Fatalf("got %q, %v; want %q", got, err, tt.want)
			}
		})
	}
}
