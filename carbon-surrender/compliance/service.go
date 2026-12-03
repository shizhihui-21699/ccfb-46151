package compliance

import (
	"fmt"
	"sort"
	"sync"
	"time"

	"carbon-surrender/domain"
	"carbon-surrender/policy"
	"carbon-surrender/registry"
)

// Service 配额清缴应用服务。
type Service struct {
	reg      *registry.Registry
	policies *policy.Registry

	mu          sync.RWMutex
	obligations map[string]*Obligation // key = entityID + "/" + year
	seq         int64

	clock func() time.Time
}

// NewService 创建应用服务。
func NewService(reg *registry.Registry, policies *policy.Registry) *Service {
	return &Service{
		reg:         reg,
		policies:    policies,
		obligations: make(map[string]*Obligation),
		clock:       time.Now,
	}
}

// SetClock 替换时钟(测试用)。
func (s *Service) SetClock(f func() time.Time) { s.clock = f }

func oblKey(entityID string, year int) string { return fmt.Sprintf("%s/%d", entityID, year) }

// OpenObligation 发放履约通知书: 建立年度清缴义务。截止日取年度规则。
func (s *Service) OpenObligation(entityID string, year int, verifiedEmissions int64) (*Obligation, error) {
	p, ok := s.policies.Get(year)
	if !ok {
		return nil, fmt.Errorf("compliance: 未配置 %d 年度清缴规则", year)
	}
	key := oblKey(entityID, year)
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.obligations[key]; exists {
		return nil, domain.ErrObligationFinalized
	}
	obl := &Obligation{
		ID:                  fmt.Sprintf("OBL-%s-%d", entityID, year),
		EntityID:            entityID,
		ComplianceYear:      year,
		VerifiedEmissions:   domain.Quantity(verifiedEmissions),
		Status:              StatusOpen,
		Deadline:            p.SurrenderDeadline,
		OpenedAt:            s.clock(),
		PendingCCERRequests: make(map[string]PendingRequest),
	}
	s.obligations[key] = obl
	return obl, nil
}

// GetObligation 查询义务。
func (s *Service) GetObligation(entityID string, year int) (*Obligation, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	obl, ok := s.obligations[oblKey(entityID, year)]
	if !ok {
		return nil, domain.ErrObligationNotFound
	}
	return obl, nil
}

// ListObligations 列出全部义务(按企业+年度排序)。
func (s *Service) ListObligations() []*Obligation {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*Obligation, 0, len(s.obligations))
	for _, o := range s.obligations {
		out = append(out, o)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].EntityID != out[j].EntityID {
			return out[i].EntityID < out[j].EntityID
		}
		return out[i].ComplianceYear < out[j].ComplianceYear
	})
	return out
}

// ApplyFinalAdjust 应用核定配额调整(多退少补), 并把扣回不足部分登记为义务欠缴。
func (s *Service) ApplyFinalAdjust(entityID string, year int, delta domain.Quantity, refID, memo string) (registry.AdjustResult, error) {
	res, err := s.reg.FinalAdjust(entityID, year, delta, refID, memo)
	if err != nil {
		return res, err
	}
	if res.Debt > 0 {
		obl, err := s.GetObligation(entityID, year)
		if err != nil {
			return res, err
		}
		obl.lock()
		obl.ClawbackDebt += res.Debt
		obl.unlock()
	}
	return res, nil
}

// nextRef 生成带前缀的过程单号。
func (s *Service) nextRef(prefix string) string {
	s.seq++
	return fmt.Sprintf("%s-%d-%d", prefix, s.clock().UnixNano(), s.seq)
}
