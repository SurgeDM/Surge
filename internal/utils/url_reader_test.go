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
		{name: "quote in comment", file: "u.csv", body: a + "\n# note,\"unfinished\n" + b + "\n", want: []string{a, b}},
		{name: "stray quote", file: "u.csv", body: "name,url\n\"open," + a + "\ntwo," + b + "\n", wantErr: "line 2"},
		{name: "numbered row without scheme", file: "u.csv", body: "name,url\n#1,example.com/a\nnext," + b + "\n", want: []string{"example.com/a", b}},
		{name: "numbered row without URL", file: "u.csv", body: "name,url\n#1,\n", wantErr: "line 2"},
		{name: "comment under header", file: "u.csv", body: "name,url\n# note\none," + a + "\n", want: []string{a}},
		{name: "ambiguous comment under header", file: "u.csv", body: "name,url\n# note, more\none," + a + "\n", wantErr: "line 2"},
		{name: "number sign header", file: "u.csv", body: "# export\n#,link,url\n1,https://e.com/page," + a + "\n", want: []string{a}},
		{name: "quoted URL and blank column", file: "u.csv", body: "url\n\"" + a + "\",\n", want: []string{a}},
		{name: "quoted URL and extra column", file: "u.csv", body: "url\n\"" + a + "\",x\n", wantErr: "line 2"},
		{name: "two URLs under only column", file: "u.csv", body: "url\n" + a + "," + b + "\n", wantErr: "line 2"},
		{name: "consecutive commas in URL", file: "u.csv", body: "https://e.com/a,,b.zip\n", wantErr: "line 1"},
		{name: "quoted URLs with semicolons", file: "u.csv", body: "\"" + a + "\";one\n\"" + b + "\";two\n", want: []string{a, b}},
		{name: "unknown semicolon header", file: "u.csv", body: "name;href\none;" + a + "\n", want: []string{a}},
		{name: "quoted multiline field", file: "u.csv", body: "note,url\n\"two\n# lines\"," + a + "\nx,\n", wantErr: "line 4"},
		{name: "Windows line endings", file: "u.csv", body: "# list\r\n\r\nname,url\r\none,\"" + a + "\"\r\n", want: []string{a}},
		{name: "empty row before header", file: "u.csv", body: ",\nname,url\none," + a + "\n", want: []string{a}},
		{name: "empty row before only column", file: "u.csv", body: "\"\",\nurl\n" + a + "\n", want: []string{a}},
		{name: "indented comment under only column", file: "u.csv", body: "url\n" + a + "\n # note, more\n", want: []string{a}},
		{name: "indented comment with URL", file: "u.csv", body: a + "\n # old, " + b + "\n", want: []string{a}},
		{name: "unknown only column", file: "u.csv", body: "File URL\n" + a + "\n", want: []string{a}},
		{name: "first row without scheme", file: "u.csv", body: "example.com/a\n" + b + "\n", want: []string{"example.com/a", b}},
		{name: "first row without scheme and extra column", file: "u.csv", body: "example.com/a,one\n" + b + ",two\n", wantErr: "line 1"},
		{name: "later comma in semicolon file", file: "u.csv", body: "one;" + a + "\ntwo;\"https://e.com/b,c\"\n", want: []string{a, "https://e.com/b,c"}},
		{name: "later comma before URL in semicolon file", file: "u.csv", body: "one;" + a + "\ntwo;" + b + ",https://e.com/c\n", want: []string{a, b + ",https://e.com/c"}},
		{name: "two possible delimiters", file: "u.csv", body: "# list\none;" + a + "," + b + "\n", wantErr: "line 2"},
		{name: "empty tab column", file: "u.csv", body: "name\turl\tmirror\n\t" + a + "\t" + b + "\n", want: []string{a}},
		{name: "quoted number sign", file: "u.csv", body: "\"#1\"," + a + "\n\"#2\"," + b + "\n", want: []string{a, b}},
		{name: "quoted number sign with semicolons", file: "u.csv", body: "\"#1\";" + a + "\n \"#2\";" + b + "\n", want: []string{a, b}},
		{name: "only spaces in last row", file: "u.csv", body: a + "\n ", want: []string{a}},
		{name: "note named url", file: "u.csv", body: "\"" + a + "\",url\n\"" + b + "\",note\n", want: []string{a, b}},
		{name: "only comments", file: "u.csv", body: "# a\n# b", wantErr: "no valid URLs"},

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
