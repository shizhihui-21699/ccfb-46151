package compliance

import (
	"time"

	"carbon-surrender/domain"
	"carbon-surrender/engine"
	"carbon-surrender/policy"
)

// buildEngineInput 把义务 + 登记快照翻译成纯引擎输入。
// 关键映射:
//   - 只有 AVAILABLE 桶进入引擎; FROZEN(挂单)、PENDING(待抵销)、SURRENDER 均排除;
//   - 待抵销 CCER 单独汇总, 只用于占用 5% 上限, 不重复计为可用资源;
//   - CEA 携带 vintage, 引擎据此拒绝借用未来年度配额。
func (s *Service) buildEngineInput(obl *Obligation, now time.Time) (engine.Input, policy.YearPolicy, error) {
	p, ok := s.policies.Get(obl.ComplianceYear)
	if !ok {
		return engine.Input{}, policy.YearPolicy{}, domain.ErrObligationNotFound
	}
	snap, err := s.reg.Snapshot(obl.EntityID)
	if err != nil {
		return engine.Input{}, policy.YearPolicy{}, err
	}

	in := engine.Input{
		EntityID:               obl.EntityID,
		ComplianceYear:         obl.ComplianceYear,
		VerifiedEmissions:      obl.EffectivePayable(), // 含核定欠缴
		AlreadySurrenderedCEA:  obl.SurrenderedCEA,
		AlreadySurrenderedCCER: obl.SurrenderedCCER,
		Now:                    now,
	}
	for _, b := range snap.Balances {
		if b.Bucket != domain.BucketAvailable {
			continue
		}
		switch b.Lot.Asset {
		case domain.AssetCEA:
			in.CEA = append(in.CEA, engine.CEAHolding{
				Lot: b.Lot, Vintage: b.Lot.Vintage, Available: b.Amount,
			})
		case domain.AssetCCER:
			info, known := snap.CCERInfo[b.Lot.CreditID]
			if !known {
				// 未登记批次属性的 CCER 不允许进入抵销(无法证明资格), 交由人工补登记。
				continue
			}
			in.CCER = append(in.CCER, engine.CCERHolding{
				Lot: b.Lot, Info: info, Available: b.Amount,
			})
		}
	}
	// 待抵销总量(跨批次汇总)。
	var pending domain.Quantity
	for _, req := range obl.PendingCCERRequests {
		pending += req.Quantity
	}
	in.PendingCCER = pending
	return in, p, nil
}

// TrialBalance 试算: 不动任何资产, 返回清缴方案与当前缺口。
// 资产部门可在履约窗口内反复调用, 评估划转/买配额/撤单决策。
func (s *Service) TrialBalance(entityID string, year int) (engine.Plan, error) {
	obl, err := s.GetObligation(entityID, year)
	if err != nil {
		return engine.Plan{}, err
	}
	obl.lock()
	defer obl.unlock()
	in, p, err := s.buildEngineInput(obl, s.clock())
	if err != nil {
		return engine.Plan{}, err
	}
	return engine.Build(in, p), nil
}

// SurrenderResult 清缴执行结果。
type SurrenderResult struct {
	Plan           engine.Plan
	Entries        []domain.LedgerEntry
	CCERRequests   []string // 新发起的待抵销申请单号(尚需省级审核)
	Completed      bool     // 执行后义务是否已足额
	OutstandingGap domain.Quantity
}

// Surrender 按引擎方案执行一次清缴(支持分批; 可在截止日前多次调用)。
//
// 执行语义:
//   - CEA 行: 直接可用桶 -> 清缴注销;
//   - CCER 行: 可用桶 -> 待抵销桶(全国履约抵销), 经 ApproveCCER 审核通过后才注销;
//   - 截止日后拒绝新清缴(整改期清缴走 Remediate, 留单独审计口径);
//   - 全程 RefID 幂等, 消息重投/调用重试不会重复注销。
func (s *Service) Surrender(entityID string, year int, idemKey string) (SurrenderResult, error) {
	obl, err := s.GetObligation(entityID, year)
	if err != nil {
		return SurrenderResult{}, err
	}
	obl.lock()
	defer obl.unlock()

	now := s.clock()
	if now.After(obl.Deadline) && obl.Status == StatusOpen {
		return SurrenderResult{}, domain.ErrDeadlinePassed
	}
	in, p, err := s.buildEngineInput(obl, now)
	if err != nil {
		return SurrenderResult{}, err
	}
	plan := engine.Build(in, p)

	res := SurrenderResult{Plan: plan}
	for _, line := range plan.Lines {
		switch line.Asset {
		case domain.AssetCEA:
			ref := idemKey + ":CEA:" + line.Lot.CreditID + lotSuffix(line.Lot)
			e, err := s.reg.SurrenderCEA(entityID, line.Lot, line.Amount, year, obl.ID, ref)
			if err != nil {
				return res, err
			}
			res.Entries = append(res.Entries, e)
			obl.SurrenderedCEA += line.Amount

		case domain.AssetCCER:
			reqID := idemKey + ":CCER:" + line.Lot.CreditID
			e, err := s.reg.MarkCCERPending(entityID, line.Lot, line.Amount, year, reqID, "清缴方案发起履约抵销")
			if err != nil {
				return res, err
			}
			res.Entries = append(res.Entries, e)
			res.CCERRequests = append(res.CCERRequests, reqID)
			obl.PendingCCERRequests[reqID] = PendingRequest{
				RequestID: reqID, Lot: line.Lot, Quantity: line.Amount, CreatedAt: now,
			}
		}
	}

	res.OutstandingGap = plan.Gap
	res.Completed = plan.Gap == 0 && obl.ClawbackDebt == 0 &&
		obl.SurrenderedTotal() >= obl.EffectivePayable()
	if res.Completed && obl.Status == StatusOpen {
		obl.Status = StatusCompleted
		obl.CompletedAt = now
	}
	return res, nil
}

// ApproveCCER 省级主管部门审核通过: 待抵销 CCER 正式注销并计入已清缴。
// 现实中审核结果由注登系统回调驱动, requestID 即回调报文里的申请单号。
func (s *Service) ApproveCCER(entityID string, year int, requestID string) (domain.LedgerEntry, error) {
	obl, err := s.GetObligation(entityID, year)
	if err != nil {
		return domain.LedgerEntry{}, err
	}
	obl.lock()
	defer obl.unlock()

	req, ok := obl.PendingCCERRequests[requestID]
	if !ok {
		return domain.LedgerEntry{}, domain.ErrUnknownLot
	}
	e, err := s.reg.SurrenderCCER(entityID, req.Lot, req.Quantity, year, obl.ID, requestID)
	if err != nil {
		return domain.LedgerEntry{}, err
	}
	delete(obl.PendingCCERRequests, requestID)
	obl.SurrenderedCCER += req.Quantity

	if obl.SurrenderedTotal() >= obl.EffectivePayable() && obl.Status == StatusOpen {
		obl.Status = StatusCompleted
		obl.CompletedAt = s.clock()
	}
	return e, nil
}

// RejectCCER 审核不通过/企业撤回: 待抵销召回可用桶, 释放被占用的 5% 额度。
func (s *Service) RejectCCER(entityID string, year int, requestID, memo string) (domain.LedgerEntry, error) {
	obl, err := s.GetObligation(entityID, year)
	if err != nil {
		return domain.LedgerEntry{}, err
	}
	obl.lock()
	defer obl.unlock()

	req, ok := obl.PendingCCERRequests[requestID]
	if !ok {
		return domain.LedgerEntry{}, domain.ErrUnknownLot
	}
	e, err := s.reg.RecallCCER(entityID, req.Lot, req.Quantity, year, requestID, memo)
	if err != nil {
		return domain.LedgerEntry{}, err
	}
	delete(obl.PendingCCERRequests, requestID)
	return e, nil
}

func lotSuffix(lot domain.LotKey) string {
	if lot.Asset == domain.AssetCEA {
		return itoa(lot.Vintage)
	}
	return lot.CreditID
}

// itoa 避免在热点文件引入 strconv 的局部小工具。
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
