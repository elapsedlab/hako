package main

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"path"
	"strings"
)

var (
	errOldWord  = errors.New("old .doc files are not supported; save it as .docx")
	errBadWord  = errors.New("cannot read this Word file: it is damaged or password-protected")
	errBigInput = errors.New("document too large to read")
)

// docMaxXML limits each unpacked part, as a small file can unpack to a huge one.
const docMaxXML = 64 << 20

// documentText returns the text of formats that need converting. ok is false
// for all others, which are read as they are.
func documentText(name string, f io.ReaderAt, size int64) (text []byte, ok bool, err error) {
	switch strings.ToLower(path.Ext(name)) {
	case ".docx":
		text, err = wordText(f, size)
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
