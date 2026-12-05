// Package retrieval 双路召回检索编排：向量召回 + BM25 关键词召回 → RRF 融合 → rerank 精排。
// 统一供 KnowledgeService.SearchInKb 与 Agent 检索使用。
package retrieval

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/pgvector/pgvector-go"
	"go.uber.org/zap"

	"gexue/internal/embedding"
	"gexue/internal/model"
	"gexue/internal/repo"
	"gexue/internal/rerank"
)

// chunkSource BM25 索引所需的分块数据源（CountChunks 作缓存版本、ListChunksForSearch 全量拉取）。
// 生产实现为 *repo.KnowledgeRepo；测试可注入内存 fake 验证缓存重建。
type chunkSource interface {
	CountChunks(ctx context.Context, kbID uint) (int64, error)
	ListChunksForSearch(ctx context.Context, kbID uint) ([]model.KnowledgeChunk, error)
}

// Retriever 检索编排器。
// reranker 可为 nil（未配置 rerank key 时跳过精排，仅返回 RRF 融合结果）。
type Retriever struct {
	repo   *repo.KnowledgeRepo
	chunks chunkSource // BM25 数据源，默认即 repo，测试可注入
	emb      embedding.Embedder
	reranker rerank.Reranker
	log      *zap.Logger

	vectorTopK  int // 向量召回数量
	keywordTopK int // BM25 召回数量
	rerankTopN  int // 送精排的候选数（从 RRF 融合结果取前 N）
	rrfK        int // RRF 常数

	bm25Cache sync.Map // kbID(uint) → *bm25CacheEntry：BM25 倒排索引缓存
}

// bm25CacheEntry BM25 索引缓存项。
type bm25CacheEntry struct {
	version int64     // 知识库分块数（COUNT），作为内容版本：变化即重建
	idx     *bm25Index
}

// searchOpts 单次检索的调用期选项。
type searchOpts struct {
	userQuery string // 用户原始输入；未指定时回退为 query
}

// SearchOption 单次检索的选项（函数式）。
type SearchOption func(*searchOpts)

// WithUserQuery 携带用户原始输入。Agent 检索时 query 是大模型改写后的知识点，
// 用此项把用户原话一并带上，供监控台对照"用户问的"与"实际检索的"。
func WithUserQuery(q string) SearchOption {
	return func(o *searchOpts) { o.userQuery = q }
}

// RetrieverOption 配置项（函数式选项，便于调用方按需覆盖）。
type RetrieverOption func(*Retriever)

// WithVectorTopK 设置向量召回数量。
func WithVectorTopK(n int) RetrieverOption { return func(r *Retriever) { r.vectorTopK = n } }

// WithKeywordTopK 设置 BM25 召回数量。
func WithKeywordTopK(n int) RetrieverOption { return func(r *Retriever) { r.keywordTopK = n } }

// WithRerankTopN 设置送精排的候选数。
func WithRerankTopN(n int) RetrieverOption { return func(r *Retriever) { r.rerankTopN = n } }

// WithRRFK 设置 RRF 融合常数。
func WithRRFK(k int) RetrieverOption { return func(r *Retriever) { r.rrfK = k } }

// NewRetriever 构造检索编排器。
func NewRetriever(r *repo.KnowledgeRepo, e embedding.Embedder, reranker rerank.Reranker, log *zap.Logger, opts ...RetrieverOption) *Retriever {
	rt := &Retriever{
		repo: r, chunks: r, emb: e, reranker: reranker, log: log,
		vectorTopK: 20, keywordTopK: 20, rerankTopN: 20, rrfK: DefaultRRFK,
	}
	for _, o := range opts {
		o(rt)
	}
	return rt
}

// Search 双路召回 → RRF 融合 → rerank 精排，返回最终 topK 分块。
// 与旧版 SearchInKb 同语义：严格限定所选知识库（kb_id 隔离）。
// opts 可携带用户原始输入（WithUserQuery），供检索监控落库对照。
func (r *Retriever) Search(ctx context.Context, userID, kbID uint, query string, topK int, opts ...SearchOption) ([]model.KnowledgeChunk, error) {
	if topK <= 0 {
		topK = 5
	}
	so := searchOpts{userQuery: query}
	for _, o := range opts {
		o(&so)
	}
	if r.emb == nil {
		return nil, fmt.Errorf("embedder not configured")
	}
	if _, err := r.repo.GetBase(ctx, userID, kbID); err != nil {
		return nil, err
	}
	t0 := time.Now()

	// ① 向量召回（HNSW + 余弦），带距离分
	vecTopK := r.vectorTopK
	if vecTopK < topK*3 {
		vecTopK = topK * 3
	}
	vecs, err := r.emb.Embed(ctx, []string{query})
	if err != nil {
		return nil, err
	}
	vecScored, err := r.repo.SearchInKbScored(ctx, kbID, pgvector.NewVector(vecs[0]), vecTopK)
	if err != nil {
		return nil, fmt.Errorf("vector recall: %w", err)
	}
	vecScore := make(map[uint]float64)
	vecChunks := make([]model.KnowledgeChunk, len(vecScored))
	for i, sc := range vecScored {
		vecChunks[i] = sc.KnowledgeChunk
		if sc.ID != 0 {
			vecScore[sc.ID] = sc.Score
		}
	}
	if r.log != nil {
		r.log.Debug("vector recall",
			zap.Uint("kb_id", kbID), zap.String("query", query),
			zap.Int("recalled", len(vecChunks)), zap.Int("topk", vecTopK))
	}

	// ② BM25 关键词召回（失败仅告警，降级为向量单路），带分
	kwTopK := r.keywordTopK
	if kwTopK < topK*3 {
		kwTopK = topK * 3
	}
	var kwChunks []model.KnowledgeChunk
	bm25Score := make(map[uint]float64)
	if idx, err := r.getBM25Index(ctx, kbID); err == nil {
		kwScored := idx.SearchScored(query, kwTopK)
		kwChunks = make([]model.KnowledgeChunk, len(kwScored))
		for i, sc := range kwScored {
			kwChunks[i] = sc.KnowledgeChunk
			if sc.ID != 0 {
				bm25Score[sc.ID] = sc.Score
			}
		}
	} else if r.log != nil {
		r.log.Warn("bm25 recall failed, fallback to vector-only",
			zap.Uint("kb_id", kbID), zap.Error(err))
	}
	if r.log != nil {
		r.log.Debug("bm25 recall",
			zap.Uint("kb_id", kbID), zap.String("query", query),
			zap.Int("recalled", len(kwChunks)), zap.Int("topk", kwTopK))
	}

	// ③ RRF 融合（带分）
	fusedScored := RRFScored([][]model.KnowledgeChunk{vecChunks, kwChunks}, r.rrfK)
	rrfScore := make(map[uint]float64)
	fused := make([]model.KnowledgeChunk, len(fusedScored))
	for i, sc := range fusedScored {
		fused[i] = sc.KnowledgeChunk
		if sc.ID != 0 {
			rrfScore[sc.ID] = sc.Score
		}
	}

	// ④ rerank 精排（未配置或失败 → 回退 RRF 结果）
	var result []model.KnowledgeChunk
	rerankScore := make(map[uint]float64)
	if r.reranker != nil && len(fused) > 0 {
		if reranked, scores, err := r.rerank(ctx, query, fused, topK); err == nil {
			result = reranked
			rerankScore = scores
			if r.log != nil {
				r.log.Debug("rerank done", zap.Uint("kb_id", kbID), zap.Int("candidates", len(fused)), zap.Int("returned", len(reranked)))
			}
		} else if r.log != nil {
			r.log.Warn("rerank failed, fallback to rrf result", zap.Error(err))
		}
	}
	if result == nil {
		result = fused
		if len(result) > topK {
			result = result[:topK]
		}
	}

	// 检索监控：组装命中明细 + 各阶段分数落库（失败不影响检索结果）
	hits := buildRetrievalHits(result, vecScore, bm25Score, rrfScore, rerankScore)
	if b, err := json.Marshal(hits); err == nil {
		_ = r.repo.SaveRetrievalLog(ctx, &model.RetrievalLog{
			UserID: userID, KbID: kbID, Query: query, UserQuery: capQuery(so.userQuery), TopK: topK,
			VecCount: len(vecScored), KwCount: len(kwChunks), FusedCount: len(fusedScored),
			LatencyMs: time.Since(t0).Milliseconds(), Hits: string(b),
		})
	}
	return result, nil
}

// buildRetrievalHits 从最终结果 + 各阶段 score map 组装监控明细。
func buildRetrievalHits(result []model.KnowledgeChunk, vecScore, bm25Score, rrfScore, rerankScore map[uint]float64) []model.RetrievalHit {
	hits := make([]model.RetrievalHit, 0, len(result))
	for i, ch := range result {
		hits = append(hits, model.RetrievalHit{
			ChunkID:   ch.ID,
			Content:   truncateForLog(ch.ContentText),
			Vector:    vecScore[ch.ID],
			BM25:      bm25Score[ch.ID],
			RRF:       rrfScore[ch.ID],
			Rerank:    rerankScore[ch.ID],
			FinalRank: i + 1,
		})
	}
	return hits
}

// capQuery 用户原始 query 截断到列宽（VARCHAR(512)），按 rune 截避免切坏中文。
func capQuery(s string) string {
	const max = 512
	if len(s) <= max {
		return s
	}
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max])
}

// truncateForLog 监控日志里的内容只留前缀，避免日志表膨胀。
func truncateForLog(s string) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= 120 {
		return string(r)
	}
	return string(r[:120]) + "…"
}

// getBM25Index 取 kbID 的 BM25 倒排索引：
//   - 缓存命中且版本（分块 COUNT）一致 → 直接复用；
//   - 缓存缺失或版本变化（新增/删除分块）→ 全量拉取分块重建并缓存。
//
// 每次查询一次 COUNT（走 kb_id 索引）+ 一次倒排查询，不再全量重建/全量打分。
func (r *Retriever) getBM25Index(ctx context.Context, kbID uint) (*bm25Index, error) {
	version, err := r.chunks.CountChunks(ctx, kbID)
	if err != nil {
		return nil, err
	}
	if v, ok := r.bm25Cache.Load(kbID); ok {
		entry := v.(*bm25CacheEntry)
		if entry.version == version {
			return entry.idx, nil
		}
	}
	allChunks, err := r.chunks.ListChunksForSearch(ctx, kbID)
	if err != nil {
		return nil, err
	}
	idx := buildBM25Index(allChunks, defaultSegmenter())
	r.bm25Cache.Store(kbID, &bm25CacheEntry{version: version, idx: idx})
	return idx, nil
}

// rerank 取融合后前 rerankTopN 送精排，按相关性分重排后截断 topK。
// documents 传给 reranker 后其 Index 指向该切片，据此重排原 chunk。
// 返回重排后的 chunk + 每个 chunk 的 rerank 分（监控用）。
func (r *Retriever) rerank(ctx context.Context, query string, fused []model.KnowledgeChunk, topK int) ([]model.KnowledgeChunk, map[uint]float64, error) {
	n := r.rerankTopN
	if n <= 0 || n > len(fused) {
		n = len(fused)
	}
	cands := fused[:n]
	docs := make([]string, len(cands))
	for i, c := range cands {
		docs[i] = c.ContentText
	}
	results, err := r.reranker.Rerank(ctx, query, docs, len(cands))
	if err != nil {
		return nil, nil, err
	}
	// Index → 原 chunk；结果已按分数降序。未覆盖的候选按原顺序追加兜底。
	scores := make(map[uint]float64)
	used := make([]bool, len(cands))
	out := make([]model.KnowledgeChunk, 0, len(results))
	for _, res := range results {
		if res.Index >= 0 && res.Index < len(cands) && !used[res.Index] {
			used[res.Index] = true
			ch := cands[res.Index]
			out = append(out, ch)
			if ch.ID != 0 {
				scores[ch.ID] = res.Score
			}
		}
	}
	for i, c := range cands {
		if !used[i] {
			out = append(out, c)
		}
	}
	if len(out) > topK {
		out = out[:topK]
	}
	return out, scores, nil
}
