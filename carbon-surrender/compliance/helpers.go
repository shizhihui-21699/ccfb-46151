package compliance

import (
	"time"

	"carbon-surrender/domain"
	"carbon-surrender/engine"
	"carbon-surrender/policy"
	"carbon-surrender/registry"
)

func buildPlan(in engine.Input, p policy.YearPolicy) engine.Plan {
	return engine.Build(in, p)
}

func pendingTotal(obl *Obligation) domain.Quantity {
	var t domain.Quantity
	for _, req := range obl.PendingCCERRequests {
		t += req.Quantity
	}
	return t
}

func snapshotPending(obl *Obligation) map[string]PendingRequest {
	out := make(map[string]PendingRequest, len(obl.PendingCCERRequests))
	for k, v := range obl.PendingCCERRequests {
		out[k] = v
	}
	return out
}

// shrinkPending 从待抵销申请中核减 qty(部分召回); 核减到 0 时删除申请。
func shrinkPending(obl *Obligation, requestID string, qty domain.Quantity) {
	req := obl.PendingCCERRequests[requestID]
	if qty >= req.Quantity {
		delete(obl.PendingCCERRequests, requestID)
		return
	}
	req.Quantity -= qty
	obl.PendingCCERRequests[requestID] = req
}

func minQty(qs ...domain.Quantity) domain.Quantity {
	m := qs[0]
	for _, q := range qs[1:] {
		if q < m {
			m = q
		}
	}
	return m
}

// reverseCEASurrenderEntries 取某义务下 CEA 清缴分录, 按入账顺序倒序(后清缴先退回)。
func reverseCEASurrenderEntries(reg *registry.Registry, obligationID string, limit domain.Quantity) []domain.LedgerEntry {
	all := reg.Ledger()
	out := make([]domain.LedgerEntry, 0)
	for i := len(all) - 1; i >= 0; i-- {
		e := all[i]
		if e.ObligationID == obligationID && e.Type == domain.EntrySurrenderCEA {
			out = append(out, e)
		}
	}
	return out
}

// ComplianceReport 履约风险报表行。
type ComplianceReport struct {
	EntityID       string
	Year           int
	Status         ObligationStatus
	Payable        domain.Quantity // 应清缴(含欠缴)
	Surrendered    domain.Quantity
	PendingCCER    domain.Quantity
	Gap            domain.Quantity
	GapReason      string
	IneligibleCCER []engine.RejectedLot
	DaysToDeadline int
	Deadline       time.Time
}

// RunComplianceScan 截止日/日常履约扫描: 重算每家企业缺口,
// 截止日仍未足额的置为 OVERDUE(限期整改), 已在整改期补足的置 REMEDIATED。
//
// 该方法可由定时任务每日调用; 纯读 + 状态翻转, 不自动动资产 ——
// 是否买配额、撤单、集团划转由资产部门决策。
func (s *Service) RunComplianceScan() ([]ComplianceReport, error) {
	now := s.clock()
	obls := s.ListObligations()
	reports := make([]ComplianceReport, 0, len(obls))
	for _, obl := range obls {
		obl.lock()
		in, p, err := s.buildEngineInput(obl, now)
		if err != nil {
			obl.unlock()
			return nil, err
		}
		plan := engine.Build(in, p)
		rep := ComplianceReport{
			EntityID:       obl.EntityID,
			Year:           obl.ComplianceYear,
			Payable:        obl.EffectivePayable(),
			Surrendered:    obl.SurrenderedTotal(),
			PendingCCER:    pendingTotal(obl),
			Gap:            plan.Gap,
			GapReason:      plan.GapReason,
			IneligibleCCER: plan.IneligibleCCER,
			Deadline:       obl.Deadline,
			DaysToDeadline: int(obl.Deadline.Sub(now).Hours() / 24),
		}

		switch obl.Status {
		case StatusOpen:
			if plan.Gap == 0 && obl.SurrenderedTotal() >= obl.EffectivePayable() {
				obl.Status = StatusCompleted
				obl.CompletedAt = now
			} else if now.After(obl.Deadline) {
				obl.Status = StatusOverdue
			}
		case StatusOverdue:
			if plan.Gap == 0 && obl.SurrenderedTotal() >= obl.EffectivePayable() {
				obl.Status = StatusRemediated
				obl.CompletedAt = now
			}
		}
		rep.Status = obl.Status
		obl.unlock()
		reports = append(reports, rep)
		_ = p
	}
	return reports, nil
}

// RecallStalePendingCCER 履约期结束 N 个工作日后自动召回仍处"待抵销"的 CCER。
// N 取年度规则 PendingRecallWorkdays(现行 15 个工作日)。
// 工作日计算这里简化为自然日 +1(生产实现应接节假日历); 召回动作本身幂等。
func (s *Service) RecallStalePendingCCER(year int) ([]domain.LedgerEntry, error) {
	p, ok := s.policies.Get(year)
	if !ok {
		return nil, domain.ErrObligationNotFound
	}
	cutoff := p.SurrenderDeadline.AddDate(0, 0, p.PendingRecallWorkdays+2) // +2 近似周末缓冲
	if !s.clock().After(cutoff) {
		return nil, nil
	}
	var recalled []domain.LedgerEntry
	for _, obl := range s.ListObligations() {
		if obl.ComplianceYear != year {
			continue
		}
		obl.lock()
		for id, req := range snapshotPending(obl) {
			e, err := s.reg.RecallCCER(obl.EntityID, req.Lot, req.Quantity, year, req.RequestID,
				"履约期结束15个工作日自动召回")
			if err != nil {
				obl.unlock()
				return recalled, err
			}
			delete(obl.PendingCCERRequests, id)
			recalled = append(recalled, e)
		}
		obl.unlock()
	}
	return recalled, nil
}
