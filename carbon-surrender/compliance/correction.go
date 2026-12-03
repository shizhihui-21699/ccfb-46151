package compliance

import (
	"fmt"

	"carbon-surrender/domain"
)

// CorrectionResult 更正重算结果。
type CorrectionResult struct {
	OldPayable      domain.Quantity
	NewPayable      domain.Quantity
	Delta           domain.Quantity // 正=义务增加, 负=义务减少
	RecomputedPlan  interface{}     // engine.Plan; 用接口避免循环引用观感问题(同模块其实可直接用类型)
	ReleasedEntries []domain.LedgerEntry
	NewGap          domain.Quantity
	StatusChanged   bool
}

// CorrectVerifiedEmissions 核查数据被更正后的统一重算入口。
//
// 对应国环规气候〔2024〕1号: 监督执法等情形调整核查结果的, 重新确定核查结果,
// 3 个工作日内重算配额调整量。本方法做的事:
//
//  1. 留痕更正记录(旧值/新值/文号), 替换义务基数;
//  2. 义务下调(排放量变小):
//     - 已清缴 CEA 超出新义务量的部分, 按"后清缴先退回"反向分录退回可用桶;
//     - CCER 超量同样从待抵销召回(尚未审核)或登记退回(已注销, 由主管部门确认);
//     - 重新试算, 义务保持 COMPLETED;
//  3. 义务上调(排放量变大):
//     - 已清缴量不足, 状态退回 OPEN, 立即重算缺口;
//     - 若新 CCER 上限小于已承诺/已注销 CCER, 标记超限(报表驱动处置, 不擅自动账);
//  4. 无论方向, 最后都跑一遍纯引擎, 输出新缺口方案供资产部门执行。
func (s *Service) CorrectVerifiedEmissions(entityID string, year int, newEmissions domain.Quantity, noticeRef string) (CorrectionResult, error) {
	obl, err := s.GetObligation(entityID, year)
	if err != nil {
		return CorrectionResult{}, err
	}
	obl.lock()
	defer obl.unlock()

	old := obl.VerifiedEmissions
	result := CorrectionResult{OldPayable: obl.EffectivePayable()}
	corr := Correction{
		ID:           s.nextRef("CORR"),
		OccurredAt:   s.clock(),
		OldEmissions: old,
		NewEmissions: newEmissions,
		NoticeRef:    noticeRef,
	}
	obl.VerifiedEmissions = newEmissions
	delta := newEmissions - old
	result.Delta = delta

	// 先取新规则下的 CCER 上限, 检查既有 CCER 承诺是否超限。
	in, p, err := s.buildEngineInput(obl, s.clock())
	if err != nil {
		return result, err
	}
	newCap := p.CCERCap(obl.EffectivePayable())

	if delta < 0 {
		// 义务下调: 退回超额清缴。
		if err := s.releaseExcess(obl, newCap, noticeRef, &result); err != nil {
			return result, err
		}
	} else if delta > 0 {
		// 义务上调: 已完成的义务重新打开。
		if obl.Status == StatusCompleted {
			obl.Status = StatusOpen
			result.StatusChanged = true
		}
	}

	// CCER 超限标记(只记录、不动账): 已注销部分须报主管部门确认处置,
	// 待抵销部分可由资产部门主动 RejectCCER 召回后重新申请。
	totalCCER := obl.SurrenderedCCER + pendingTotal(obl)
	if totalCCER > newCap {
		corr.RecalcSummary += fmt.Sprintf(
			"; 警告: CCER承诺/已用量%d吨超过新上限%d吨, 待主管部门处置", totalCCER, newCap)
	}

	// 重新试算, 输出新缺口。
	in, p, err = s.buildEngineInput(obl, s.clock())
	if err != nil {
		return result, err
	}
	plan := buildPlan(in, p)
	result.RecomputedPlan = plan
	result.NewPayable = obl.EffectivePayable()
	result.NewGap = plan.Gap

	if plan.Gap == 0 && obl.SurrenderedTotal() >= obl.EffectivePayable() && obl.Status == StatusOpen {
		obl.Status = StatusCompleted
		obl.CompletedAt = s.clock()
		result.StatusChanged = true
	}
	corr.RecalcSummary = fmt.Sprintf("核查排放量 %d -> %d; 重算缺口=%d; CCER新上限=%d%s",
		old, newEmissions, plan.Gap, newCap, corr.RecalcSummary)
	obl.Corrections = append(obl.Corrections, corr)
	return result, nil
}

// releaseExcess 义务下调时退回多清缴的资产。
func (s *Service) releaseExcess(obl *Obligation, newCap domain.Quantity, noticeRef string, result *CorrectionResult) error {
	// 1) 待抵销 CCER 超新上限的部分优先召回(还没注销, 成本最低)。
	if total := obl.SurrenderedCCER + pendingTotal(obl); total > newCap {
		excess := total - newCap
		for id, req := range snapshotPending(obl) {
			if excess <= 0 {
				break
			}
			take := minQty(req.Quantity, excess)
			e, err := s.reg.RecallCCER(obl.EntityID, req.Lot, take, obl.ComplianceYear, req.RequestID,
				"核查更正: CCER超新上限召回")
			if err != nil {
				return err
			}
			result.ReleasedEntries = append(result.ReleasedEntries, e)
			shrinkPending(obl, id, take)
			excess -= take
		}
	}

	// 2) CEA 多清缴部分退回。已注销 CEA 按注登确认的核减/退回流程,
	//    这里以反向分录表达, 与原清缴分录勾稽。
	if total := obl.SurrenderedTotal(); total > obl.EffectivePayable() {
		ceaExcess := obl.SurrenderedCEA
		if obl.SurrenderedTotal()-obl.EffectivePayable() < ceaExcess {
			ceaExcess = obl.SurrenderedTotal() - obl.EffectivePayable()
		}
		// 找最近的 CEA 清缴分录做反向(后清缴先退回)。
		for _, e := range reverseCEASurrenderEntries(s.reg, obl.ID, ceaExcess) {
			releaseQty := minQty(e.Quantity, ceaExcess)
			rel, err := s.reg.ReleaseSurrender(obl.EntityID, e, releaseQty,
				noticeRef+":REL:"+e.RefID)
			if err != nil {
				return err
			}
			result.ReleasedEntries = append(result.ReleasedEntries, rel)
			obl.SurrenderedCEA -= releaseQty
			ceaExcess -= releaseQty
			if ceaExcess <= 0 {
				break
			}
		}
	}
	return nil
}
