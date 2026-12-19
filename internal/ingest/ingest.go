// Package ingest turns uploaded spreadsheets (.csv, .xlsx) into typed tables.
//
// The first non-empty row is taken as the header. Each column's type is
// inferred from its values: number, date, or text. Numbers accept Indonesian
// and international formats ("Rp 1.250.000", "1,250,000.50", "1.250,5").
// GUESS: real customer sheets may have title rows above the header or merged
// cells; the column-mapping step in the design doc will handle those later.
package ingest

import (
	"bytes"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/xuri/excelize/v2"
)

const (
	TypeNumber = "number"
	TypeDate   = "date"
	TypeText   = "text"
)

type Column struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

// Table is one parsed sheet. Values are float64 (number), "YYYY-MM-DD"
// strings (date), strings (text), or nil (empty cell).
type Table struct {
	Name    string
	Columns []Column
	Rows    [][]any
}

var ErrUnsupported = errors.New("unsupported file type: upload .csv or .xlsx")

// IsSpreadsheet reports whether a file name looks like a sheet we can parse.
func IsSpreadsheet(filename string) bool {
	switch strings.ToLower(filepath.Ext(filename)) {
	case ".csv", ".xlsx", ".xlsm":
		return true
	}
	return false
}

// Parse reads a spreadsheet. maxRows caps the rows read per sheet.
func Parse(filename string, r io.Reader, maxRows int) ([]Table, error) {
	switch strings.ToLower(filepath.Ext(filename)) {
	case ".csv":
		t, err := parseCSV(strings.TrimSuffix(filepath.Base(filename), filepath.Ext(filename)), r, maxRows)
		if err != nil {
			return nil, err
		}
		return []Table{t}, nil
	case ".xlsx", ".xlsm":
		return parseXLSX(r, maxRows)
	default:
		return nil, ErrUnsupported
	}
}

func parseCSV(name string, r io.Reader, maxRows int) (Table, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return Table{}, err
	}
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")) // UTF-8 BOM from Excel
	if !utf8.Valid(data) {
		return Table{}, errors.New("csv is not valid UTF-8; save it as 'CSV UTF-8' and upload again")
	}
	cr := csv.NewReader(bytes.NewReader(data))
	cr.FieldsPerRecord = -1
	cr.LazyQuotes = true
	cr.Comma = sniffDelimiter(data)
	var raw [][]string
	for {
		rec, err := cr.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return Table{}, fmt.Errorf("read csv: %w", err)
		}
		raw = append(raw, rec)
		if len(raw) > maxRows+50 { // header and blank rows allowance
			break
		}
	}
	return build(name, raw, maxRows)
}

// sniffDelimiter picks ';' when the header line has more semicolons than
// commas, which is common for CSVs exported with Indonesian locale settings.
func sniffDelimiter(data []byte) rune {
	line := data
	if i := bytes.IndexByte(data, '\n'); i >= 0 {
		line = data[:i]
	}
	if bytes.Count(line, []byte(";")) > bytes.Count(line, []byte(",")) {
		return ';'
	}
	return ','
}

func parseXLSX(r io.Reader, maxRows int) ([]Table, error) {
	f, err := excelize.OpenReader(r)
	if err != nil {
		return nil, fmt.Errorf("open xlsx: %w", err)
	}
	defer f.Close()
	var tables []Table
	for _, sheet := range f.GetSheetList() {
		rows, err := f.Rows(sheet)
		if err != nil {
			return nil, err
		}
		var raw [][]string
		for rows.Next() {
			cols, err := rows.Columns()
			if err != nil {
				rows.Close()
				return nil, err
			}
			raw = append(raw, cols)
			if len(raw) > maxRows+50 {
				break
			}
		}
		rows.Close()
		t, err := build(sheet, raw, maxRows)
		if err != nil {
			continue // skip empty or headerless sheets
		}
		tables = append(tables, t)
	}
	if len(tables) == 0 {
		return nil, errors.New("no sheet with a header row and data was found")
	}
	return tables, nil
}

func build(name string, raw [][]string, maxRows int) (Table, error) {
	// Header = first row with at least one non-empty cell.
	start := -1
	for i, r := range raw {
		if !blank(r) {
			start = i
			break
		}
	}
	if start < 0 {
		return Table{}, errors.New("sheet is empty")
	}
	header := raw[start]
	names := make([]string, len(header))
	seen := map[string]int{}
	for i, h := range header {
		n := strings.TrimSpace(h)
		if n == "" {
			n = fmt.Sprintf("column_%d", i+1)
		}
		if c := seen[strings.ToLower(n)]; c > 0 {
			n = fmt.Sprintf("%s_%d", n, c+1)
		}
		seen[strings.ToLower(n)]++
		names[i] = n
	}

	var body [][]string
	for _, r := range raw[start+1:] {
		if blank(r) {
			continue
		}
		if len(body) >= maxRows {
			break
		}
		row := make([]string, len(names))
		for i := range names {
			if i < len(r) {
				row[i] = strings.TrimSpace(r[i])
			}
		}
		body = append(body, row)
	}
	if len(body) == 0 {
		return Table{}, errors.New("sheet has a header but no data rows")
	}

	cols := make([]Column, len(names))
	for i, n := range names {
		cols[i] = Column{Name: n, Type: inferType(body, i)}
	}
	rows := make([][]any, len(body))
	for ri, r := range body {
		out := make([]any, len(cols))
		for ci, c := range cols {
			out[ci] = convert(r[ci], c.Type)
		}
		rows[ri] = out
	}
	return Table{Name: name, Columns: cols, Rows: rows}, nil
}

func blank(r []string) bool {
	for _, c := range r {
		if strings.TrimSpace(c) != "" {
			return false
		}
	}
	return true
}

// inferType picks number or date when at least 90% of non-empty cells parse.
func inferType(rows [][]string, col int) string {
	var n, nums, dates int
	for _, r := range rows {
		v := r[col]
		if v == "" {
			continue
		}
		n++
		if _, ok := ParseNumber(v); ok {
			nums++
		} else if _, ok := ParseDate(v); ok {
			dates++
		}
	}
	if n == 0 {
		return TypeText
	}
	switch {
	case float64(nums) >= 0.9*float64(n):
		return TypeNumber
	case float64(dates) >= 0.9*float64(n):
		return TypeDate
	}
	return TypeText
}

func convert(v, typ string) any {
	if v == "" {
		return nil
	}
	switch typ {
	case TypeNumber:
		if f, ok := ParseNumber(v); ok {
			return f
		}
		return nil
	case TypeDate:
		if d, ok := ParseDate(v); ok {
			return d.Format("2006-01-02")
		}
		return nil
	}
	return v
}

var (
	reDotThousands   = regexp.MustCompile(`^\d{1,3}(\.\d{3})+$`)
	reCommaThousands = regexp.MustCompile(`^\d{1,3}(,\d{3})+$`)
)

// ParseNumber understands currency prefixes, percent signs, parentheses for
// negatives, and both "." and "," as thousands or decimal separators.
func ParseNumber(s string) (float64, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	neg := false
	if strings.HasPrefix(s, "(") && strings.HasSuffix(s, ")") {
		neg = true
		s = s[1 : len(s)-1]
	}
	low := strings.ToLower(s)
	for _, p := range []string{"rp.", "rp", "idr", "usd", "$"} {
		if strings.HasPrefix(low, p) {
			s = s[len(p):]
			low = low[len(p):]
			break
		}
	}
	s = strings.TrimSuffix(strings.TrimSpace(s), "%")
	s = strings.ReplaceAll(s, " ", "")
	s = strings.ReplaceAll(s, "\u00a0", "")
	if strings.HasPrefix(s, "-") {
		neg = !neg
		s = s[1:]
	}
	if s == "" {
		return 0, false
	}
	dot, comma := strings.LastIndex(s, "."), strings.LastIndex(s, ",")
	switch {
	case dot >= 0 && comma >= 0:
		if comma > dot { // 1.234,56
			s = strings.ReplaceAll(s, ".", "")
			s = strings.Replace(s, ",", ".", 1)
		} else { // 1,234.56
			s = strings.ReplaceAll(s, ",", "")
		}
	case reDotThousands.MatchString(s): // 1.250.000 (Indonesian thousands)
		s = strings.ReplaceAll(s, ".", "")
	case reCommaThousands.MatchString(s): // 1,250,000
		s = strings.ReplaceAll(s, ",", "")
	case comma >= 0 && strings.Count(s, ",") == 1: // 12,5 (decimal comma)
		s = strings.Replace(s, ",", ".", 1)
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, false
	}
	if neg {
		f = -f
	}
	return f, true
}

var dateLayouts = []string{
	"2006-01-02", "2006/01/02", "02/01/2006", "2/1/2006", "02-01-2006",
	"01-02-06", "1/2/06", "2006-01-02 15:04:05", "2006-01-02T15:04:05Z07:00",
	"02 Jan 2006", "2 Jan 2006", "Jan 2, 2006", "02-Jan-2006", "January 2006", "Jan 2006", "2006-01",
}

// ParseDate accepts common sheet date formats. Slashed dates are read
// day-first (DD/MM/YYYY), the Indonesian convention. GUESS: confirm with
// real customer files; US-style sheets would need a per-tenant setting.
func ParseDate(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	for _, l := range dateLayouts {
		if t, err := time.Parse(l, s); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}
