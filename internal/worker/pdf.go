package worker

import (
	"bytes"
	"context"
	"fmt"
	"io"

	"github.com/ledongthuc/pdf"
)

// PDFText returns the text layer of a PDF. A PDF that the library cannot read returns an error.
func PDFText(ctx context.Context, b []byte) (string, error) {
	var text string
	err := run(ctx, "pdf", pdfTime, b, &text)
	return text, err
}

func pdfJob(b []byte) (any, error) {
	r, err := pdf.NewReader(bytes.NewReader(b), int64(len(b)))
	if err != nil {
		return nil, err
	}
	rd, err := r.GetPlainText()
	if err != nil {
		return nil, err
	}
	out, err := io.ReadAll(io.LimitReader(rd, maxOutput+1))
	if err == nil && len(out) > maxOutput {
		err = fmt.Errorf("the PDF has more than %d bytes of text", maxOutput)
	}
	return string(out), err
}
