package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log"
	"path"
	"strings"
	"time"

	pdf "github.com/Detective-XH/gopdf"
)

var (
	errOldWord  = errors.New("old .doc files are not supported; save it as .docx")
	errBadWord  = errors.New("cannot read this Word file: it is damaged or password-protected")
	errBadPDF   = errors.New("cannot read this PDF: it is damaged or not supported")
	errLocked   = errors.New("this PDF needs a password")
	errNoText   = errors.New("this PDF has no text; it is probably a scan, and hako cannot recognize text in images")
	errBigInput = errors.New("document too large to read")
)

// docMaxXML limits each unpacked part, as a small file can unpack to a huge one.
const docMaxXML = 64 << 20

// docMaxPage limits one unpacked PDF page, docMaxText the text of a whole PDF,
// and docMaxTime the time that takes, checked between pages. pdfSlot has only one slot because a hostile file can use much memory.
const (
	docMaxPage = 8 << 20
	docMaxText = 32 << 20
	docMaxTime = 30 * time.Second
)

var pdfSlot = make(chan struct{}, 1)

// documentText returns the text of formats that need converting. ok is false
// for all others, which are read as they are.
func documentText(ctx context.Context, name string, f io.ReaderAt, size int64) (text []byte, ok bool, err error) {
	switch strings.ToLower(path.Ext(name)) {
	case ".docx":
		text, err = wordText(f, size)
		return text, true, err
	case ".pdf":
		text, err = pdfText(ctx, f, size)
		return text, true, err
	}
	return nil, false, nil
}

// wordText returns the body of a .docx file, then its footnotes and endnotes.
func wordText(f io.ReaderAt, size int64) ([]byte, error) {
	z, err := zip.NewReader(f, size)
	if err != nil {
		return nil, errBadWord
	}
	body := wordBody(z)
	var out []byte
	for _, name := range []string{body, path.Join(path.Dir(body), "footnotes.xml"), path.Join(path.Dir(body), "endnotes.xml")} {
		part, err := z.Open(name)
		if err != nil {
			if name == body {
				return nil, errBadWord
			}
			continue
		}
		out, err = appendWordXML(out, part)
		part.Close()
		if err != nil {
			return nil, err
		}
	}
	return bytes.TrimSpace(out), nil
}

// wordBody finds the main part, which some programs do not call document.xml.
func wordBody(z *zip.Reader) string {
	const usual = "word/document.xml"
	f, err := z.Open("_rels/.rels")
	if err != nil {
		return usual
	}
	defer f.Close()
	var rels struct {
		List []struct {
			Type   string `xml:"Type,attr"`
			Target string `xml:"Target,attr"`
		} `xml:"Relationship"`
	}
	if xml.NewDecoder(io.LimitReader(f, 1<<20)).Decode(&rels) == nil {
		for _, r := range rels.List {
			if strings.HasSuffix(r.Type, "/officeDocument") {
				return clean(r.Target)
			}
		}
	}
	return usual
}

// appendWordXML adds the text of one part. Paragraphs end in a newline; a table
// row is one line with tabs between its cells.
func appendWordXML(out []byte, part io.Reader) ([]byte, error) {
	limited := &io.LimitedReader{R: part, N: docMaxXML}
	d := xml.NewDecoder(limited)
	cells, inText := 0, false
	newline := func() {
		if cells > 0 {
			out = append(out, ' ')
		} else {
			out = append(out, '\n')
		}
	}
	for {
		tok, err := d.Token()
		if limited.N <= 0 {
			return nil, errBigInput
		}
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, errBadWord
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "pPr", // its tabs are settings, not text
				"moveFrom", // the old place of text that was moved
				"Fallback": // repeats the content for older programs
				if err := d.Skip(); err != nil {
					if limited.N <= 0 {
						return nil, errBigInput
					}
					return nil, errBadWord
				}
			case "t":
				inText = true
			case "tab":
				out = append(out, '\t')
			case "br", "cr":
				newline()
			case "noBreakHyphen":
				out = append(out, '-')
			case "tc":
				cells++
			}
		case xml.CharData:
			if inText {
				out = append(out, t...)
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "t":
				inText = false
			case "p":
				newline()
			case "tc":
				cells--
				out = append(bytes.TrimRight(out, " "), '\t')
			case "tr":
				out = bytes.TrimSuffix(out, []byte("\t"))
				newline()
			}
		}
	}
}

// pdfText returns the text line by line, with a marker before every page.
func pdfText(ctx context.Context, f io.ReaderAt, size int64) (text []byte, err error) {
	ctx, cancel := context.WithTimeout(ctx, docMaxTime)
	defer cancel()
	select {
	case pdfSlot <- struct{}{}:
		defer func() { <-pdfSlot }()
	case <-ctx.Done():
		return nil, errBigInput
	}
	defer func() { // the parser panics on some damaged files
		if e := recover(); e != nil {
			log.Printf("reading a PDF: %v", e)
			text, err = nil, errBadPDF
		}
	}()
	r, err := pdf.NewReader(f, size)
	if errors.Is(err, pdf.ErrInvalidPassword) {
		return nil, errLocked
	} else if err != nil {
		return nil, errBadPDF
	}
	var out bytes.Buffer
	found, failed := false, false
	for n, page := range r.Pages() {
		if ctx.Err() != nil || out.Len() > docMaxText {
			return nil, errBigInput
		}
		fmt.Fprintf(&out, "[page %d]\n", n)
		var lines []pdf.Line
		err := errBigInput
		if fits(page) {
			lines, err = page.Lines()
		}
		if err != nil {
			failed = true
			out.WriteString("[hako: this page cannot be read]\n")
		}
		for _, l := range lines {
			found = true
			writePDFLine(&out, l)
		}
	}
	switch {
	case found:
		return bytes.TrimSpace(out.Bytes()), nil
	case failed:
		return nil, errBadPDF
	}
	return nil, errNoText
}

// fits reports whether the page unpacks to a size that is safe to lay out,
// which takes many times that much memory.
func fits(page pdf.Page) bool {
	left := int64(docMaxPage)
	count := func(stream pdf.Value) {
		if stream.Kind() == pdf.Stream && left > 0 {
			r := stream.Reader()
			n, _ := io.CopyN(io.Discard, r, left)
			r.Close()
			left -= n
		}
	}
	contents := page.V.Key("Contents")
	count(contents)
	for i := range contents.Len() {
		count(contents.Index(i))
	}
	objects := page.Resources().Key("XObject")
	for _, name := range objects.Keys() {
		if o := objects.Key(name); o.Key("Subtype").Name() == "Form" {
			count(o)
		}
	}
	return left > 0
}

// writePDFLine puts a tab where the page has a wide gap, as between columns.
func writePDFLine(out *bytes.Buffer, l pdf.Line) {
	rest := l.S // has the spaces, but not those between Chinese characters
	for i, w := range l.Words {
		after, space := strings.CutPrefix(rest, " ")
		rest = strings.TrimPrefix(after, w.S)
		if i > 0 {
			prev := l.Words[i-1]
			switch gap := w.X - prev.X - prev.W; {
			case gap > 1.5*l.H:
				out.WriteByte('\t')
			case space || gap > 0.25*l.H:
				out.WriteByte(' ')
			}
		}
		// Word's bullets come from a symbol font without a Unicode meaning.
		out.WriteString(strings.ReplaceAll(w.S, "\uf0b7", "•"))
	}
	out.WriteByte('\n')
}
