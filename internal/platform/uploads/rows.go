package uploads

import (
	"bufio"
	"bytes"
	"encoding/csv"
	"errors"
	"fmt"
	"io"

	"github.com/xuri/excelize/v2"
)

// ErrUnreadable is a stored file that can't be read as its type.
var ErrUnreadable = errors.New("uploads: the file can't be read")

// Rows yields a file's rows, header first; io.EOF after the last.
type Rows interface {
	Next() ([]string, error)
}

// OpenRows reads r as contentType's rows, streaming. A CSV is read as it
// arrives, with its separator (comma, semicolon or tab) taken from the
// header line. An XLSX is a zip, which can only be read whole: it's held
// in memory, within the upload cap, and its first sheet's rows are
// streamed from there. (Contacts' imports read files the same way, with
// their own copy from before this was shared; task 7.11.)
func OpenRows(contentType ContentType, r io.Reader) (Rows, error) {
	switch contentType {
	case CSV:
		br := bufio.NewReaderSize(r, 64<<10)
		head, _ := br.Peek(64 << 10)
		if i := bytes.IndexByte(head, '\n'); i >= 0 {
			head = head[:i]
		}
		cr := csv.NewReader(br)
		cr.Comma = separator(head)
		cr.FieldsPerRecord = -1
		cr.LazyQuotes = true
		cr.ReuseRecord = true
		return csvRows{cr}, nil
	case XLSX:
		data, err := io.ReadAll(r)
		if err != nil {
			return nil, err
		}
		f, err := excelize.OpenReader(bytes.NewReader(data))
		if err != nil {
			return nil, fmt.Errorf("%w: not a workbook", ErrUnreadable)
		}
		sheets := f.GetSheetList()
		if len(sheets) == 0 {
			_ = f.Close()
			return nil, fmt.Errorf("%w: no sheet", ErrUnreadable)
		}
		rows, err := f.Rows(sheets[0])
		if err != nil {
			_ = f.Close()
			return nil, fmt.Errorf("%w: %v", ErrUnreadable, err)
		}
		return &xlsxRows{f: f, rows: rows}, nil
	}
	return nil, fmt.Errorf("%w: unknown type %q", ErrUnreadable, contentType)
}

// separator picks whichever of comma, semicolon or tab the header line
// has most of; a comma when it has none.
func separator(header []byte) rune {
	best, n := ',', bytes.Count(header, []byte(","))
	for _, c := range []rune{';', '\t'} {
		if m := bytes.Count(header, []byte(string(c))); m > n {
			best, n = c, m
		}
	}
	return best
}

type csvRows struct{ r *csv.Reader }

func (c csvRows) Next() ([]string, error) {
	rec, err := c.r.Read()
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%w: %v", ErrUnreadable, err)
	}
	return rec, err
}

type xlsxRows struct {
	f    *excelize.File
	rows *excelize.Rows
	done bool
}

func (x *xlsxRows) Next() ([]string, error) {
	if x.done || !x.rows.Next() {
		if !x.done {
			x.done = true
			_ = x.rows.Close()
			_ = x.f.Close()
		}
		if err := x.rows.Error(); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrUnreadable, err)
		}
		return nil, io.EOF
	}
	cols, err := x.rows.Columns()
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnreadable, err)
	}
	return cols, nil
}
