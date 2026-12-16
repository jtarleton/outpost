// Package sqlfilter rewrites a mysqldump stream on the fly so a dump taken
// from Aurora MySQL imports into a local server:
//
//   - SET @@GLOBAL.GTID_PURGED … (possibly spanning lines) is dropped: it needs
//     SUPER and fails on any server with its own GTID history.
//   - SET @@SESSION.SQL_LOG_BIN and the @MYSQLDUMP_TEMP_LOG_BIN save/restore
//     pair are dropped: they need SUPER too.
//   - DEFINER=user@host clauses are removed from views, triggers and routines
//     (including inside /*!50013 … */ version comments), so objects are owned
//     by the importing user instead of an Aurora user that doesn't exist here.
//
// Data lines (INSERT/REPLACE) are never inspected or rewritten — a row may
// legitimately contain the text "DEFINER=" — and are streamed through without
// being buffered whole, since one extended INSERT can be many megabytes.
package sqlfilter

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"regexp"
)

// Stats counts what was changed, for the op log.
type Stats struct {
	Lines             int64 `json:"lines"`
	StatementsDropped int64 `json:"statements_dropped"`
	DefinersRemoved   int64 `json:"definers_removed"`
	Bytes             int64 `json:"bytes"`
}

const (
	readBuf = 1 << 20 // per-chunk read size
	// maxStatementLine caps how much of a non-data line is held to filter it.
	// DDL lines are small; anything longer is streamed through unfiltered.
	maxStatementLine = 16 << 20
)

var (
	quoted  = "(?:`[^`]*`|'[^']*'|\"[^\"]*\"|[^\\s@`'\"*/]+)"
	definer = regexp.MustCompile(`(?i)DEFINER\s*=\s*(?:CURRENT_USER(?:\s*\(\s*\))?|` + quoted + `\s*@\s*` + quoted + `)\s*`)
	// emptyVersioned is what's left of /*!50017 DEFINER=…*/ once the definer
	// is gone.
	emptyVersioned = regexp.MustCompile(`/\*!\d+\s*\*/\s?`)
)

// Copy filters src into dst until EOF.
func Copy(dst io.Writer, src io.Reader) (Stats, error) {
	f := &filter{dst: dst}
	br := bufio.NewReaderSize(src, readBuf)
	var line []byte      // accumulating a non-data line longer than readBuf
	passthrough := false // inside a long data line: stream until newline

	for {
		chunk, err := br.ReadSlice('\n')
		if len(chunk) > 0 {
			complete := chunk[len(chunk)-1] == '\n'
			switch {
			case passthrough:
				if werr := f.write(chunk); werr != nil {
					return f.stats, werr
				}
				if complete {
					passthrough = false
					f.stats.Lines++
				}
			case line == nil && !complete && isData(chunk):
				// Start of a long INSERT: stream it.
				if werr := f.write(chunk); werr != nil {
					return f.stats, werr
				}
				passthrough = true
			case !complete && err == bufio.ErrBufferFull:
				line = append(line, chunk...)
				if len(line) > maxStatementLine {
					if werr := f.write(line); werr != nil {
						return f.stats, werr
					}
					line, passthrough = nil, true
				}
			default:
				var full []byte
				if line != nil {
					full = append(line, chunk...)
					line = nil
				} else {
					full = chunk
				}
				if werr := f.line(full); werr != nil {
					return f.stats, werr
				}
			}
		}
		if err != nil {
			if errors.Is(err, bufio.ErrBufferFull) {
				continue
			}
			if errors.Is(err, io.EOF) {
				if line != nil {
					if werr := f.line(line); werr != nil {
						return f.stats, werr
					}
				}
				return f.stats, nil
			}
			return f.stats, err
		}
	}
}

type filter struct {
	dst      io.Writer
	stats    Stats
	skipping bool // inside a multi-line statement being dropped
}

func (f *filter) write(b []byte) error {
	n, err := f.dst.Write(b)
	f.stats.Bytes += int64(n)
	return err
}

func isData(b []byte) bool {
	t := bytes.TrimLeft(b, " \t")
	return hasPrefixFold(t, "INSERT ") || hasPrefixFold(t, "REPLACE ")
}

func hasPrefixFold(b []byte, prefix string) bool {
	return len(b) >= len(prefix) && bytes.EqualFold(b[:len(prefix)], []byte(prefix))
}

func endsStatement(b []byte) bool {
	return bytes.HasSuffix(bytes.TrimRight(b, " \t\r\n"), []byte(";"))
}

// line handles one complete line (including its newline, if any).
func (f *filter) line(b []byte) error {
	f.stats.Lines++

	if f.skipping {
		if endsStatement(b) {
			f.skipping = false
		}
		return nil
	}
	if isData(b) {
		return f.write(b)
	}

	t := bytes.TrimLeft(b, " \t")
	if hasPrefixFold(t, "SET @@GLOBAL.GTID_PURGED") {
		f.stats.StatementsDropped++
		if !endsStatement(b) {
			f.skipping = true
		}
		return nil
	}
	if hasPrefixFold(t, "SET @") && bytes.Contains(bytes.ToUpper(t), []byte("SQL_LOG_BIN")) {
		f.stats.StatementsDropped++
		if !endsStatement(b) {
			f.skipping = true
		}
		return nil
	}

	if bytes.Contains(bytes.ToUpper(b), []byte("DEFINER")) {
		n := int64(len(definer.FindAllIndex(b, -1)))
		if n > 0 {
			b = definer.ReplaceAll(b, nil)
			b = emptyVersioned.ReplaceAll(b, nil)
			f.stats.DefinersRemoved += n
		}
	}
	return f.write(b)
}
