package main

import (
	"archive/zip"
	"bytes"
	"strings"
	"testing"
)

func makeZip(t *testing.T, parts map[string]string) string {
	t.Helper()
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	for name, text := range parts {
		w, err := z.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		w.Write([]byte(text))
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.String()
}

func wordXML(body string) string {
	return `<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main" xmlns:mc="mc"><w:body>` +
		body + `</w:body></w:document>`
}

func TestMCPReadWord(t *testing.T) {
	c := setup(t)
	b := c.bot("bot", "", true)
	read := func(name string, parts map[string]string) string {
		t.Helper()
		c.put(name, makeZip(t, parts))
		return b.ok("read_file", object{"path": name})
	}

	got := read("報告.DOCX", map[string]string{
		"word/document.xml": wordXML(`<w:p><w:pPr><w:tabs><w:tab/></w:tabs></w:pPr><w:r><w:t>病人</w:t><w:tab/><w:t>王小明</w:t><w:br/><w:t>A &amp; B</w:t></w:r></w:p>
			<w:p><w:del><w:r><w:delText>gone</w:delText></w:r></w:del><w:moveFrom><w:r><w:t>moved</w:t></w:r></w:moveFrom></w:p>
			<w:tbl><w:tr><w:tc><w:p><w:r><w:t>右眼</w:t></w:r></w:p><w:p><w:r><w:t>R</w:t></w:r></w:p></w:tc><w:tc><w:p><w:r><w:t>1.0</w:t></w:r></w:p></w:tc></w:tr></w:tbl>
			<mc:AlternateContent><mc:Choice><w:p><w:r><w:t>box</w:t></w:r></w:p></mc:Choice><mc:Fallback><w:p><w:r><w:t>box</w:t></w:r></w:p></mc:Fallback></mc:AlternateContent>`),
		"word/footnotes.xml": wordXML(`<w:p><w:r><w:t>note</w:t></w:r></w:p>`),
	})
	if want := "病人\t王小明\nA & B\n\n右眼 R\t1.0\nbox\nnote"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if got := b.ok("read_file", object{"path": "報告.DOCX", "limit": 4}); !strings.HasPrefix(got, "病\n") || !strings.Contains(got, "offset 3]") {
		t.Fatalf("got %q", got)
	}

	got = read("renamed.docx", map[string]string{
		"_rels/.rels":        `<Relationships><Relationship Type="http://x/officeDocument" Target="/word/document2.xml"/></Relationships>`,
		"word/document2.xml": wordXML(`<w:p><w:r><w:t>two</w:t></w:r></w:p>`),
	})
	if got != "two" {
		t.Fatalf("got %q", got)
	}

	c.put("bad.docx", "not a zip")
	c.put("empty.docx", makeZip(t, map[string]string{"x": "y"}))
	c.put("broken.docx", makeZip(t, map[string]string{"word/document.xml": "<w:p><w:t>x"}))
	c.put("huge.docx", makeZip(t, map[string]string{"word/document.xml": wordXML(strings.Repeat(" ", docMaxXML))}))
	c.put("old.doc", "\xd0\xcf\x11\xe0\x00")
	for name, want := range map[string]error{"bad.docx": errBadWord, "empty.docx": errBadWord,
		"broken.docx": errBadWord, "huge.docx": errBigInput, "old.doc": errOldWord} {
		if text, failed := b.call("read_file", object{"path": name}); !failed || text != want.Error() {
			t.Errorf("%s: got %q", name, text)
		}
	}
}

func TestMCPReadPlain(t *testing.T) {
	c := setup(t)
	b := c.bot("bot", "", true)
	for _, name := range []string{"a.txt", "a.md", "a.csv"} {
		c.put(name, "名稱,數量\n蘋果,3\n")
		if got := b.ok("read_file", object{"path": name}); got != "名稱,數量\n蘋果,3\n" {
			t.Errorf("%s: got %q", name, got)
		}
	}
}
