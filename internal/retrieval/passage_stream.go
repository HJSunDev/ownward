package retrieval

import (
	"bufio"
	"io"
	"math"
	"unicode"
)

func (s QueryTextScorer) maxWordLen() int {
	m := 0
	for w := range s.words {
		if len(w) > m {
			m = len(w)
		}
	}
	return m
}

func (s QueryTextScorer) visitDistinctStringIndices(text string, seenBuf []uint64, visit func(int)) {
	var seenSmall uint64
	useLarge := len(s.weights) > 64
	if useLarge {
		for i := range seenBuf {
			seenBuf[i] = 0
		}
	}
	mark := func(index int) {
		if !useLarge {
			bit := uint64(1) << index
			if seenSmall&bit == 0 {
				seenSmall |= bit
				visit(index)
			}
			return
		}
		wordIdx, bit := index/64, uint64(1)<<uint(index%64)
		if seenBuf[wordIdx]&bit == 0 {
			seenBuf[wordIdx] |= bit
			visit(index)
		}
	}
	maxW := s.maxWordLen()
	var word []rune
	if maxW > 0 {
		word = make([]rune, 0, min(32, maxW))
	}
	wordOverflow := false
	flushWord := func() {
		if len(word) > 0 && !wordOverflow {
			if index, exists := s.words[string(word)]; exists {
				mark(index)
			}
		}
		word = word[:0]
		wordOverflow = false
	}
	var previousCJK rune
	previousWasCJK := false
	for _, current := range text {
		current = unicode.ToLower(current)
		switch {
		case isCJK(current):
			flushWord()
			if index, exists := s.singleCJK[current]; exists {
				mark(index)
			}
			if previousWasCJK && len(s.pairCJK) > 0 {
				if index, exists := s.pairCJK[[2]rune{previousCJK, current}]; exists {
					mark(index)
				}
			}
			previousCJK, previousWasCJK = current, true
		case unicode.IsLetter(current) || unicode.IsDigit(current):
			previousWasCJK = false
			if maxW == 0 || wordOverflow || len(word) >= maxW {
				wordOverflow = true
			} else {
				word = append(word, current)
			}
		default:
			flushWord()
			previousWasCJK = false
		}
	}
	flushWord()
}

// NewStreamPassageTextScorer retains only the query vocabulary and its passage
// frequencies. The source can contain any number of bounded passages.
func NewStreamPassageTextScorer(query string, walk func(func(string) error) error) (QueryTextScorer, error) {
	s := NewQueryTextScorer(query)
	if len(s.weights) == 0 {
		return s, nil
	}
	counts := make([]int, len(s.weights))
	var seenBuf []uint64
	if len(s.weights) > 64 {
		seenBuf = make([]uint64, (len(s.weights)+63)/64)
	}
	passages := 0
	err := walk(func(text string) error {
		passages++
		s.visitDistinctStringIndices(text, seenBuf, func(idx int) {
			counts[idx]++
		})
		return nil
	})
	if err != nil {
		return s, err
	}
	if passages > 0 {
		for i := range s.weights {
			s.weights[i] *= math.Log1p(float64(passages) / float64(1+counts[i]))
		}
	}
	return s, nil
}

func (s QueryTextScorer) ScoreReader(r io.Reader) (float64, error) {
	if len(s.weights) == 0 {
		_, err := io.CopyBuffer(io.Discard, r, make([]byte, 4096))
		return 0, err
	}
	var seenSmall uint64
	var seenLarge []uint64
	if len(s.weights) > 64 {
		seenLarge = make([]uint64, (len(s.weights)+63)/64)
	}
	score := 0.0
	mark := func(index int) {
		if len(seenLarge) == 0 {
			bit := uint64(1) << index
			if seenSmall&bit == 0 {
				seenSmall |= bit
				score += s.weights[index]
			}
			return
		}
		wordIdx, bit := index/64, uint64(1)<<uint(index%64)
		if seenLarge[wordIdx]&bit == 0 {
			seenLarge[wordIdx] |= bit
			score += s.weights[index]
		}
	}
	maxW := s.maxWordLen()
	var word []rune
	if maxW > 0 {
		word = make([]rune, 0, min(32, maxW))
	}
	wordOverflow := false
	flushWord := func() {
		if len(word) > 0 && !wordOverflow {
			if index, exists := s.words[string(word)]; exists {
				mark(index)
			}
		}
		word = word[:0]
		wordOverflow = false
	}
	br := bufio.NewReaderSize(r, 4096)
	var previousCJK rune
	previousWasCJK := false
	for {
		v, _, err := br.ReadRune()
		if err == io.EOF {
			flushWord()
			return score, nil
		}
		if err != nil {
			return score, err
		}
		v = unicode.ToLower(v)
		switch {
		case isCJK(v):
			flushWord()
			if index, exists := s.singleCJK[v]; exists {
				mark(index)
			}
			if previousWasCJK && len(s.pairCJK) > 0 {
				if index, exists := s.pairCJK[[2]rune{previousCJK, v}]; exists {
					mark(index)
				}
			}
			previousCJK, previousWasCJK = v, true
		case unicode.IsLetter(v) || unicode.IsDigit(v):
			previousWasCJK = false
			if maxW == 0 || wordOverflow || len(word) >= maxW {
				wordOverflow = true
			} else {
				word = append(word, v)
			}
		default:
			flushWord()
			previousWasCJK = false
		}
	}
}
