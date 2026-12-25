package main

import (
	"archive/zip"
	"bytes"
	"compress/zlib"
	"fmt"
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

// makePDF returns a PDF with one page per content stream. Its font uses Big5.
func makePDF(trailer string, pages ...string) string {
	var objs []string
	var kids strings.Builder
	for i, content := range pages {
		var z bytes.Buffer
		w := zlib.NewWriter(&z)
		w.Write([]byte(content))
		w.Close()
		fmt.Fprintf(&kids, "%d 0 R ", 4+2*i)
		objs = append(objs,
			fmt.Sprintf("<</Type/Page/Parent 2 0 R/MediaBox[0 0 600 800]/Resources<</Font<</F 3 0 R>>>>/Contents %d 0 R>>", 5+2*i),
			fmt.Sprintf("<</Filter/FlateDecode/Length %d>>stream\n%s\nendstream", z.Len(), z.String()))
	}
	objs = append([]string{"<</Type/Catalog/Pages 2 0 R>>",
		fmt.Sprintf("<</Type/Pages/Kids[%s]/Count %d>>", kids.String(), len(pages)),
		"<</Type/Font/Subtype/Type0/BaseFont/MingLiU/Encoding/ETen-B5-H/DescendantFonts[<</Type/Font/Subtype/CIDFontType2" +
			"/BaseFont/MingLiU/CIDSystemInfo<</Registry(Adobe)/Ordering(CNS1)/Supplement 0>>/DW 1000>>]>>"}, objs...)
	out := "%PDF-1.4\n"
	xref := fmt.Sprintf("xref\n0 %d\n0000000000 65535 f \n", len(objs)+1)
	for i, o := range objs {
		xref += fmt.Sprintf("%010d 00000 n \n", len(out))
		out += fmt.Sprintf("%d 0 obj%sendobj\n", i+1, o)
	}
	return out + xref + fmt.Sprintf("trailer<</Size %d/Root 1 0 R%s>>\nstartxref\n%d\n%%%%EOF", len(objs)+1, trailer, len(out))
}

func TestMCPReadPDF(t *testing.T) {
	c := setup(t)
	b := c.bot("bot", "", true)
	// 右眼, a wide gap, then 左眼, and 右眼 on the next line and page.
	const right, left = "<a56bb2b4> Tj", "<a5aab2b4> Tj"
	c.put("eye.PDF", makePDF("", "BT /F 12 Tf 72 700 Td "+right+" 200 0 Td "+left+" -200 -20 Td "+right+" ET",
		"BT /F 12 Tf 72 700 Td "+left+" ET"))
	const want = "[page 1]\n右眼\t左眼\n右眼\n[page 2]\n左眼"
	if got := b.ok("read_file", object{"path": "eye.PDF"}); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if got := b.ok("read_file", object{"path": "eye.PDF", "offset": 9, "limit": 4}); !strings.HasPrefix(got, "右\n") {
		t.Fatalf("got %q", got)
	}

	c.put("scan.pdf", makePDF("", "0 0 99 99 re f"))
	c.put("bad.pdf", "%PDF-1.4\nnothing here")
	c.put("huge.pdf", makePDF("", strings.Repeat("BT /F 12 Tf "+right+" ET ", docMaxPage/20)))
	c.put("locked.pdf", makePDF("/Encrypt<</Filter/Standard/V 1/R 2/P -4/O<"+strings.Repeat("00", 32)+">/U<"+
		strings.Repeat("00", 32)+">>>/ID[<00><00>]", "BT ET"))
	for name, want := range map[string]error{"scan.pdf": errNoText, "bad.pdf": errBadPDF,
		"huge.pdf": errBadPDF, "locked.pdf": errLocked} {
		if text, failed := b.call("read_file", object{"path": name}); !failed || text != want.Error() {
			t.Errorf("%s: got %q", name, text)
		}
	}
}
