package uploads_test

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/xuri/excelize/v2"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/uploads"
)

func readAll(t *testing.T, r uploads.Rows) [][]string {
	t.Helper()
	var out [][]string
	for {
		rec, err := r.Next()
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, append([]string(nil), rec...))
	}
}

func TestOpenRows(t *testing.T) {
	for name, c := range map[string]struct{ in, want string }{
		"commas":      {"phone,name\n0700000001,Ada\n", "[[phone name] [0700000001 Ada]]"},
		"semicolons":  {"phone;name\n0700000001;Ada\n", "[[phone name] [0700000001 Ada]]"},
		"tabs":        {"phone\tname\n0700000001\tAda\n", "[[phone name] [0700000001 Ada]]"},
		"ragged rows": {"phone\n0700000001,extra\n\n0700000002\n", "[[phone] [0700000001 extra] [0700000002]]"},
	} {
		r, err := uploads.OpenRows(uploads.CSV, strings.NewReader(c.in))
		if err != nil {
			t.Fatal(err)
		}
		if got := fmt.Sprint(readAll(t, r)); got != c.want {
			t.Errorf("%s: %s, want %s", name, got, c.want)
		}
	}

	f := excelize.NewFile()
	_ = f.SetCellValue("Sheet1", "A1", "msisdn")
	_ = f.SetCellValue("Sheet1", "A2", 254700000001)
	var buf bytes.Buffer
	if err := f.Write(&buf); err != nil {
		t.Fatal(err)
	}
	r, err := uploads.OpenRows(uploads.XLSX, &buf)
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(readAll(t, r)); got != "[[msisdn] [254700000001]]" {
		t.Errorf("xlsx: %s", got)
	}
	if _, err := uploads.OpenRows(uploads.XLSX, strings.NewReader("not a zip")); !errors.Is(err, uploads.ErrUnreadable) {
		t.Errorf("not a workbook: %v", err)
	}
	if _, err := uploads.OpenRows("image/png", strings.NewReader("x")); !errors.Is(err, uploads.ErrUnreadable) {
		t.Errorf("unknown type: %v", err)
	}
}
