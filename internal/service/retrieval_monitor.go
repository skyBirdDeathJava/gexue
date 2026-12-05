package service

import (
	"context"
	"encoding/json"
	"fmt"

	"go.uber.org/zap"

	"gexue/internal/eval"
	"gexue/internal/model"
	"gexue/internal/repo"
	"gexue/internal/retrieval"
)

// RetrievalMonitor 检索监控：检索日志查询 + 评测集管理 + 评测运行（确定性指标）。
type RetrievalMonitor struct {
	repo *repo.KnowledgeRepo
	rt   *retrieval.Retriever
	log  *zap.Logger
}

func NewRetrievalMonitor(r *repo.KnowledgeRepo, rt *retrieval.Retriever, log *zap.Logger) *RetrievalMonitor {
	return &RetrievalMonitor{repo: r, rt: rt, log: log}
}

// ---- 检索日志 ----

func (s *RetrievalMonitor) ListLogs(ctx context.Context, kbID uint, query string, limit int) ([]model.RetrievalLog, error) {
	return s.repo.ListRetrievalLogs(ctx, kbID, query, limit)
}

// ---- 评测集 ----

func (s *RetrievalMonitor) ListCases(ctx context.Context, kbID uint) ([]model.RetrievalEvalCase, error) {
	return s.repo.ListEvalCases(ctx, kbID)
}

func (s *RetrievalMonitor) CreateCase(ctx context.Context, kbID uint, query string, relevantIDs []uint) error {
	b, _ := json.Marshal(relevantIDs)
	return s.repo.CreateEvalCase(ctx, &model.RetrievalEvalCase{KbID: kbID, Query: query, Relevant: string(b)})
}

func (s *RetrievalMonitor) DeleteCase(ctx context.Context, id uint) error {
	return s.repo.DeleteEvalCase(ctx, id)
}

// ---- 评测运行 ----

// RunEval 对某知识库评测集跑一遍检索，计算 P@k/R@k/MRR/NDCG，存运行 + 逐 case 结果。
func (s *RetrievalMonitor) RunEval(ctx context.Context, userID, kbID uint, k, topK int) (*model.RetrievalEvalRun, error) {
	if k <= 0 {
		k = 5
	}
	if topK <= 0 {
		topK = 5
	}
	cases, err := s.repo.ListEvalCases(ctx, kbID)
	if err != nil {
		return nil, err
	}
	if len(cases) == 0 {
		return nil, fmt.Errorf("kb %d 暂无评测集（先添加 query + 相关 chunk id）", kbID)
	}
	run := &model.RetrievalEvalRun{KbID: kbID, K: k, TopK: topK}
	if err := s.repo.CreateEvalRun(ctx, run); err != nil {
		return nil, err
	}

	var sumP, sumR, sumM, sumN float64
	var results []model.RetrievalEvalResult
	for _, c := range cases {
		relevant := parseRelevantIDs(c.Relevant)
		chunks, err := s.rt.Search(ctx, userID, kbID, c.Query, topK)
		if err != nil {
			s.log.Warn("eval search failed", zap.Uint("case", c.ID), zap.String("query", c.Query), zap.Error(err))
			continue
		}
		retrieved := make([]uint, len(chunks))
		for i, ch := range chunks {
			retrieved[i] = ch.ID
		}
		p := eval.PrecisionAtK(retrieved, relevant, k)
		r := eval.RecallAtK(retrieved, relevant, k)
		m := eval.MRR(retrieved, relevant)
		n := eval.NDCGAtK(retrieved, relevant, k)
		sumP += p
		sumR += r
		sumM += m
		sumN += n
		results = append(results, model.RetrievalEvalResult{
			RunID: run.ID, CaseID: c.ID, Query: c.Query,
			Precision: p, Recall: r, MRR: m, NDCG: n, Retrieved: len(retrieved),
		})
	}
	if len(results) == 0 {
		return run, fmt.Errorf("所有 case 检索失败，未产出指标")
	}
	run.AvgPrecision = sumP / float64(len(results))
	run.AvgRecall = sumR / float64(len(results))
	run.AvgMRR = sumM / float64(len(results))
	run.AvgNDCG = sumN / float64(len(results))
	if err := s.repo.UpdateEvalRunAverages(ctx, run); err != nil {
		return run, err
	}
	if err := s.repo.SaveEvalResults(ctx, results); err != nil {
		return run, err
	}
	return run, nil
}

// ListRuns 历次评测运行（趋势）。
func (s *RetrievalMonitor) ListRuns(ctx context.Context, kbID uint, limit int) ([]model.RetrievalEvalRun, error) {
	return s.repo.ListEvalRuns(ctx, kbID, limit)
}

// GetRunResults 单次运行逐 case 明细。
func (s *RetrievalMonitor) GetRunResults(ctx context.Context, runID uint) ([]model.RetrievalEvalResult, error) {
	return s.repo.ListEvalResultsByRun(ctx, runID)
}

// parseRelevantIDs 把存储的 []uint JSON 解析成相关集合。
func parseRelevantIDs(s string) map[uint]bool {
	var ids []uint
	if s != "" {
		_ = json.Unmarshal([]byte(s), &ids)
	}
	rel := make(map[uint]bool, len(ids))
	for _, id := range ids {
		rel[id] = true
	}
	return rel
}
