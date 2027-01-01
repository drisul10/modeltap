package codex

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"modeltap/internal/api"
	"modeltap/internal/fake"
	"modeltap/internal/prompt"
	"modeltap/internal/worker"
)

// testPDF builds a one-page PDF. With text, the page has a text layer.
func testPDF(text string) []byte {
	content := ""
	if text != "" {
		content = fmt.Sprintf("BT /F1 12 Tf 10 50 Td (%s) Tj ET", text)
	}
	objs := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 300 100] /Contents 4 0 R /Resources << /Font << /F1 5 0 R >> >> >>",
		fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(content), content),
		"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>",
	}
	return pdfOf(objs...)
}

func pdfOf(objs ...string) []byte {
	var b bytes.Buffer
	b.WriteString("%PDF-1.4\n")
	offsets := make([]int, len(objs))
	for i, o := range objs {
		offsets[i] = b.Len()
		fmt.Fprintf(&b, "%d 0 obj\n%s\nendobj\n", i+1, o)
	}
	xref := b.Len()
	fmt.Fprintf(&b, "xref\n0 %d\n0000000000 65535 f \n", len(objs)+1)
	for _, off := range offsets {
		fmt.Fprintf(&b, "%010d 00000 n \n", off)
	}
	fmt.Fprintf(&b, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objs)+1, xref)
	return b.Bytes()
}

var png = append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 64)...)

func imageBlock(b []byte) prompt.Block {
	return prompt.Block{"type": "image", "source": &api.Source{Type: "base64", MediaType: "image/png", Data: base64.StdEncoding.EncodeToString(b)}}
}

// FR-032.1: WHEN a codex request has image blocks, THE system SHALL write each image to the run
// folder and pass it as a local image input in its place in the prompt.
func TestFR032_1_CodexImages(t *testing.T) {
	e := setup(t, fake.Scenario{Runs: []fake.Run{{Lines: clean()}}}, nil)
	req := request(t, "r1", prompt.Block{"type": "text", "text": "before "}, imageBlock(png), prompt.Block{"type": "text", "text": " between "},
		imageBlock(append(append([]byte(nil), png...), 1)), prompt.Block{"type": "text", "text": " after"})
	if o, _ := run(e, req); o.Err != nil || o.Failure != nil {
		t.Fatalf("%v %+v", o.Err, o.Failure)
	}
	var input []map[string]any
	b, _ := json.Marshal(params(t, reqs(t, e), "turn/start")["input"])
	json.Unmarshal(b, &input)
	var kinds []string
	for _, in := range input {
		kinds = append(kinds, in["type"].(string))
	}
	if strings.Join(kinds, ",") != "text,localImage,text,localImage,text" {
		t.Fatalf("input %v", input)
	}
	ec := fake.Echoes(t, e.link)[0]
	p1 := input[1]["path"].(string)
	if filepath.Dir(p1) != ec.Cwd && !strings.HasSuffix(filepath.ToSlash(p1), "/r1/image-1.png") {
		t.Fatalf("image path %s outside the run folder %s", p1, ec.Cwd)
	}
	// The echo stores file text as JSON, which replaces the bytes that are not UTF-8, so the check
	// compares the readable part and the last byte.
	f1, f2 := ec.FileText["image-1.png"], ec.FileText["image-2.png"]
	if ec.Files["image-1.png"] != fake.Mode(0o600) || ec.Files["image-2.png"] != fake.Mode(0o600) || !strings.Contains(f1, "PNG") || strings.HasSuffix(f1, "\x01") || !strings.HasSuffix(f2, "\x01") {
		t.Fatalf("image files %v", ec.Files)
	}
	if _, err := os.Stat(p1); !os.IsNotExist(err) {
		t.Fatal("image file left after the run")
	}
}

// FR-032.2: WHEN a codex request has a plain-text document, THE system SHALL pass its text in its
// place in the prompt.
// FR-032.3: WHEN a codex request has a PDF document, THE system SHALL extract the text layer of the
// PDF and pass it as text in its place in the prompt. IF the PDF has no text layer, THEN THE system
// SHALL return HTTP 400 with type invalid_request_error and start no run.
func TestFR032_2_3_CodexDocuments(t *testing.T) {
	if got, err := worker.PDFText(context.Background(), testPDF("PELICAN-5521")); err != nil || !strings.Contains(got, "PELICAN-5521") {
		t.Fatalf("PDF text %q %v", got, err)
	}
	pdfDoc := func(b []byte) prompt.Block {
		return prompt.Block{"type": "document", "title": "Report", "source": &api.Source{Type: "base64", MediaType: "application/pdf", Data: base64.StdEncoding.EncodeToString(b)}}
	}
	textDoc := prompt.Block{"type": "document", "context": "notes", "source": &api.Source{Type: "text", MediaType: "text/plain", Data: "TEXT-DOC-BODY"}}
	in, err := encode(context.Background(), []prompt.Block{{"type": "text", "text": "Read: "}, textDoc, pdfDoc(testPDF("PELICAN-5521")), {"type": "text", "text": "Answer."}})
	if err != nil {
		t.Fatal(err)
	}
	var items []item
	json.Unmarshal(in, &items)
	if len(items) != 1 || items[0].Type != "text" {
		t.Fatalf("items %+v", items)
	}
	s := items[0].Text
	i1, i2, i3 := strings.Index(s, "TEXT-DOC-BODY"), strings.Index(s, "PELICAN-5521"), strings.Index(s, "Answer.")
	if !(strings.HasPrefix(s, "Read: ") && i1 > 0 && i2 > i1 && i3 > i2) || !strings.Contains(s, `title="Report"`) || !strings.Contains(s, `context="notes"`) {
		t.Fatalf("text %q", s)
	}
	for name, b := range map[string][]byte{"no text layer": testPDF(""), "not a PDF": []byte("%PDF-1.4\ngarbage")} {
		_, err := encode(context.Background(), []prompt.Block{pdfDoc(b)})
		ae, ok := err.(*api.Error)
		if !ok || ae.Status != 400 || ae.Type != "invalid_request_error" || !strings.Contains(ae.Message, "text layer") {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if _, err := encode(context.Background(), []prompt.Block{{"type": "document", "source": &api.Source{Type: "url", URL: "https://x/y.pdf"}}}); err == nil {
		t.Fatal("a URL document was accepted on codex")
	}
}

// FR-049.1: small PDF documents with a large text cannot fill the memory. The request gets HTTP 413.
func TestFR049_1_LargeTextInSmallPDFs(t *testing.T) {
	var z bytes.Buffer
	w := zlib.NewWriter(&z)
	fmt.Fprintf(w, "BT /F1 12 Tf 10 50 Td (%s) Tj ET", strings.Repeat("a", 6<<20))
	w.Close()
	stream := fmt.Sprintf("<< /Length %d /Filter /FlateDecode >>\nstream\n%s\nendstream", z.Len(), z.String())
	pdf := pdfOf("<< /Type /Catalog /Pages 2 0 R >>", "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 300 100] /Contents 4 0 R /Resources << /Font << /F1 5 0 R >> >> >>", stream,
		"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>")
	doc := prompt.Block{"type": "document", "source": &api.Source{Type: "base64", MediaType: "application/pdf", Data: base64.StdEncoding.EncodeToString(pdf)}}
	if _, err := encode(context.Background(), []prompt.Block{doc}); err != nil {
		t.Fatal(err)
	}
	_, err := encode(context.Background(), []prompt.Block{doc, imageBlock(png), doc, imageBlock(png), doc, doc, doc, doc})
	if ae, ok := err.(*api.Error); !ok || ae.Status != 413 || ae.Type != "request_too_large" {
		t.Fatalf("%v", err)
	}
}
