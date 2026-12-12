package core

import (
	"bufio"
	"context"
	"errors"
	"io"
	"math"
	"unicode/utf8"

	"github.com/HJSunDev/ownward/internal/contract"
)

const fullEmbeddingBytes = 40960
const sampledEmbeddingWindows = 130

// visitRawWindows holds a single model input. Ordinary assets are covered
// without gaps. For larger assets the first and last windows are endpoints
// of an evenly spaced sample; adjacent samples may overlap at the threshold.
func visitRawWindows(ctx context.Context, source io.Reader, size int64, visit func(string) error) error {
	if size < 0 {
		return errors.New("无效的正文长度")
	}
	if size == 0 {
		return visit("")
	}
	r := bufio.NewReaderSize(source, 8192)
	var pos int64
	for i := int64(0); pos < size; i++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if size > fullEmbeddingBytes {
			if i == sampledEmbeddingWindows {
				break
			}
			distance := size - semanticEmbeddingChunkBytes
			target := distance/(sampledEmbeddingWindows-1)*i + (distance%(sampledEmbeddingWindows-1))*i/(sampledEmbeddingWindows-1)
			for pos < target {
				n, e := r.Discard(int(min(target-pos, 64*1024)))
				pos += int64(n)
				if e != nil {
					return e
				}
			}
		}
		n := int(min(int64(semanticEmbeddingChunkBytes), size-pos))
		data, err := r.Peek(n)
		if err != nil {
			return err
		}
		start := 0
		if size > fullEmbeddingBytes {
			for start < len(data) && !utf8.RuneStart(data[start]) {
				start++
			}
		}
		end := start
		for end < len(data) && utf8.FullRune(data[end:]) {
			ru, k := utf8.DecodeRune(data[end:])
			if ru == utf8.RuneError && k == 1 {
				return errors.New("正文 UTF-8 损坏")
			}
			end += k
		}
		if end == start {
			return errors.New("正文缺少完整字符")
		}
		if err = visit(string(data[start:end])); err != nil {
			return err
		}
		if size <= fullEmbeddingBytes {
			if _, err = r.Discard(end); err != nil {
				return err
			}
			pos += int64(end)
		}
	}
	return nil
}

type embeddingAccumulator struct{ sum [512]float64 }

func (a *embeddingAccumulator) add(v []float32) error {
	if len(v) != len(a.sum) {
		return errors.New("嵌入向量维度不符")
	}
	for i, x := range v {
		f := float64(x)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return errors.New("嵌入向量含非有限值")
		}
		a.sum[i] += f
	}
	return nil
}
func (a *embeddingAccumulator) normalized() ([]float32, error) {
	var norm float64
	for _, v := range a.sum {
		norm += v * v
	}
	if norm == 0 {
		return nil, errors.New("聚合向量为零")
	}
	norm = math.Sqrt(norm)
	out := make([]float32, len(a.sum))
	for i, x := range a.sum {
		out[i] = float32(x / norm)
	}
	return out, nil
}

func embedRawBody(ctx context.Context, embedder contract.VectorCapability, source io.Reader, size int64) ([]float32, error) {
	var a embeddingAccumulator
	err := visitRawWindows(ctx, source, size, func(text string) error {
		vectors, err := embedDocumentsPriority(ctx, embedder, []string{text}, isOrganizationWorker(ctx))
		if err != nil {
			return err
		}
		if len(vectors) != 1 {
			return errors.New("嵌入向量数量不符")
		}
		return a.add(vectors[0])
	})
	if err != nil {
		return nil, err
	}
	return a.normalized()
}

func (s *StreamingAssets) baseVector(ctx context.Context, m contract.AssetMeta, embedder contract.VectorCapability) ([]float32, error) {
	r, e := s.Store.OpenContentForUpdate(ctx, m.ID, m.Revision, true)
	if e != nil {
		return nil, e
	}
	v, e := embedRawBody(ctx, embedder, r, m.ContentBytes)
	return v, errors.Join(e, r.Close())
}
