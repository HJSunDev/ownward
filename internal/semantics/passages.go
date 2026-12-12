package semantics

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"
)

type Passage struct {
	Index     int    `json:"index"`
	StartRune int64  `json:"start_rune"`
	EndRune   int64  `json:"end_rune"`
	Text      string `json:"text"`
}

// Newlines belong to the preceding passage. An overlong line is split at
// whole runes, so neither numbering nor offsets depend on the response budget.
func VisitPassages(ctx context.Context, src io.Reader, visit func(Passage) error) (int, int64, error) {
	r := bufio.NewReaderSize(src, 8192)
	var text strings.Builder
	var start, end int64
	index := 0
	emit := func() error {
		err := visit(Passage{Index: index, StartRune: start, EndRune: end, Text: text.String()})
		text.Reset()
		start = end
		index++
		return err
	}
	for {
		if err := ctx.Err(); err != nil {
			return index, end, err
		}
		ch, n, err := r.ReadRune()
		if err == io.EOF {
			if start < end {
				err = emit()
			} else {
				err = nil
			}
			return index, end, err
		}
		if err != nil {
			return index, end, err
		}
		if ch == utf8.RuneError && n == 1 {
			return index, end, errors.New("正文不是完整的 UTF-8")
		}
		text.WriteRune(ch)
		end++
		if ch == '\n' || end-start == 2048 {
			if err = emit(); err != nil {
				return index, end, err
			}
		}
	}
}

// PassageBounds resolves the public inclusive passage pair into a half-open
// rune range without retaining the source or building an unbounded index.
func PassageBounds(ctx context.Context, source io.Reader, first, last int) (start, end, total int64, err error) {
	if first < 0 || last < first {
		return 0, 0, 0, errors.New("无效的段落范围")
	}
	count, total, err := VisitPassages(ctx, source, func(p Passage) error {
		if p.Index == first {
			start = p.StartRune
		}
		if p.Index == last {
			end = p.EndRune
		}
		return nil
	})
	if err == nil && last >= count {
		err = fmt.Errorf("段落编号超出范围，当前共有 %d 段", count)
	}
	return start, end, total, err
}
