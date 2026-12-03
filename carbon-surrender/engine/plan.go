// Package engine 是清缴缺口计算的纯函数内核:
// 给定持仓快照 + 年度规则 + 义务量, 输出一份确定性的清缴方案(用什么、用多少、缺口多少)。
//
// 纯函数意味着: 不持锁、不碰账本、不读系统时钟, 同样输入必然同样输出,
// 重算(核查更正)、模拟试算、单元测试都复用同一段逻辑。
package engine

import (
	"sort"
	"time"

	"carbon-surrender/domain"
	"carbon-surrender/policy"
)

// CEAHolding 一批可用于清缴的 CEA 持仓(仅可用桶; 冻结/待抵销/已清缴均不可用)。
type CEAHolding struct {
	Lot       domain.LotKey
	Vintage   int
	Available domain.Quantity
}

// CCERHolding 一批可考虑用于抵销的 CCER 可用持仓及其资格属性。
type CCERHolding struct {
	Lot       domain.LotKey
	Info      domain.CCERLotInfo
	Available domain.Quantity
}

// Input 清缴试算输入。
type Input struct {
	EntityID       string
	ComplianceYear int
	// VerifiedEmissions 经核查排放量 = 应清缴配额量(清缴义务基数)。
	VerifiedEmissions domain.Quantity
	// AlreadySurrendered 已清缴量(更正重算时可能非零)。
	AlreadySurrenderedCEA  domain.Quantity
	AlreadySurrenderedCCER domain.Quantity
	// PendingCCER 已在"待抵销"桶、等待主管部门审核的 CCER 量。
	// 它们已承诺用于本义务, 占用 5% 上限, 但尚未形成有效清缴。
	PendingCCER domain.Quantity
	CEA         []CEAHolding
	CCER        []CCERHolding
	Now         time.Time // 规则判断的当前时间(注入, 便于测试)
}

// PlanLine 方案中的一条资产动用明细。
type PlanLine struct {
	Asset  domain.AssetType
	Lot    domain.LotKey
	Amount domain.Quantity
	Reason string
}

// RejectedLot 资格过滤记录。
type RejectedLot struct {
	CreditID string
	Amount   domain.Quantity
	Reason   string
}

// Plan 清缴方案。
type Plan struct {
	ComplianceYear int
	Payable        domain.Quantity // 应清缴配额量(=核查排放量)

	CCERCap              domain.Quantity // 5% 硬上限
	CCERPlanned          domain.Quantity // 本次拟新动用 CCER
	CCERIncludingPending domain.Quantity // 含待抵销在内的 CCER 总承诺量(须 <= Cap)
	CEAPlanned           domain.Quantity // 本次拟动用 CEA

	Lines []PlanLine

	// Gap 按方案执行后仍无法覆盖的缺口; 0 表示可足额清缴。
	// 缺口只可能由 CEA 资源不足产生(CCER 受上限约束, 不能用来填 CEA 缺口)。
	Gap domain.Quantity
	// GapReason 缺口构成的可读解释, 供履约风险报表使用。
	GapReason string

	// IneligibleCCER 被规则过滤掉的 CCER 批次及原因。
	IneligibleCCER []RejectedLot
}

// Build 依据年度规则生成清缴方案。
//
// 计算顺序(每一步都可在审计报告中复现):
//  1. 基数: Payable = 核查排放量;
//  2. CCER 资格过滤: 计入期日期、签发日期、方法学白名单、自有项目限制、旧 CCER 期限;
//  3. CCER 上限: cap = Payable * 5%, 再扣除已在待抵销桶的承诺量, 剩余额度才是新动用空间;
//  4. CEA 资格过滤: 仅 vintage <= 履约年度(当年配额 + 历年结转), 冻结桶不计;
//  5. CEA 按 vintage 升序动用(先结转的旧配额, 后当年配额), 保留新配额的流动性;
//  6. 剩余未覆盖部分即为缺口。
func Build(in Input, p policy.YearPolicy) Plan {
	plan := Plan{
		ComplianceYear: in.ComplianceYear,
		Payable:        in.VerifiedEmissions,
		CCERCap:        p.CCERCap(in.VerifiedEmissions),
	}

	remaining := in.VerifiedEmissions
	// 已清缴部分先冲减剩余义务(更正重算场景)。
	if done := in.AlreadySurrenderedCEA + in.AlreadySurrenderedCCER; done < remaining {
		remaining -= done
	} else {
		remaining = 0
	}

	// ---- 2&3. CCER ----
	ccerRoom := plan.CCERCap - in.PendingCCER - in.AlreadySurrenderedCCER
	if ccerRoom < 0 {
		// 已承诺/已用 CCER 超出新口径上限(更正后基数变小可能发生), 不再新增, 交由更正流程处理。
		ccerRoom = 0
	}
	eligibleCCER := make([]CCERHolding, 0, len(in.CCER))
	for _, h := range in.CCER {
		if h.Available <= 0 {
			continue
		}
		if ok, reason := p.IsCCEREligible(h.Info, in.EntityID, in.Now); !ok {
			plan.IneligibleCCER = append(plan.IneligibleCCER, RejectedLot{
				CreditID: h.Lot.CreditID, Amount: h.Available, Reason: reason,
			})
			continue
		}
		eligibleCCER = append(eligibleCCER, h)
	}
	// 确定性顺序: 先到期/旧批次优先(旧 CCER 有使用期限, 先用), 同批按 CreditID。
	sort.Slice(eligibleCCER, func(i, j int) bool {
		a, b := eligibleCCER[i].Info, eligibleCCER[j].Info
		if a.Legacy != b.Legacy {
			return a.Legacy // 旧 CCER 排前
		}
		if !a.IssuedAt.Equal(b.IssuedAt) {
			return a.IssuedAt.Before(b.IssuedAt)
		}
		return eligibleCCER[i].Lot.CreditID < eligibleCCER[j].Lot.CreditID
	})
	for _, h := range eligibleCCER {
		if remaining <= 0 || ccerRoom <= 0 {
			break
		}
		take := minQty(h.Available, remaining, ccerRoom)
		if take <= 0 {
			continue
		}
		plan.Lines = append(plan.Lines, PlanLine{
			Asset: domain.AssetCCER, Lot: h.Lot, Amount: take,
			Reason: "CCER抵销(5%上限内)",
		})
		plan.CCERPlanned += take
		ccerRoom -= take
		remaining -= take
	}
	plan.CCERIncludingPending = plan.CCERPlanned + in.PendingCCER + in.AlreadySurrenderedCCER

	// ---- 4&5. CEA: 仅用可用桶、vintage <= 履约年度 ----
	usableCEA := make([]CEAHolding, 0, len(in.CEA))
	var frozenOrFuture domain.Quantity
	for _, h := range in.CEA {
		if h.Available <= 0 {
			continue
		}
		if !policy.IsCEAVintageUsable(h.Vintage, in.ComplianceYear) {
			frozenOrFuture += h.Available // 未来年度配额: 禁止借用
			continue
		}
		usableCEA = append(usableCEA, h)
	}
	sort.Slice(usableCEA, func(i, j int) bool {
		if usableCEA[i].Vintage != usableCEA[j].Vintage {
			return usableCEA[i].Vintage < usableCEA[j].Vintage // 先旧后新: 优先消耗结转配额
		}
		return lotKeyLess(usableCEA[i].Lot, usableCEA[j].Lot)
	})
	for _, h := range usableCEA {
		if remaining <= 0 {
			break
		}
		take := minQty(h.Available, remaining)
		plan.Lines = append(plan.Lines, PlanLine{
			Asset: domain.AssetCEA, Lot: h.Lot, Amount: take,
			Reason: "配额清缴(结转优先)",
		})
		plan.CEAPlanned += take
		remaining -= take
	}

	// ---- 6. 缺口 ----
	plan.Gap = remaining
	if remaining > 0 {
		plan.GapReason = "可用配额(含历年结转)与合规CCER不足以覆盖应清缴量"
		if frozenOrFuture > 0 {
			plan.GapReason += "; 另有未来年度配额不可借用"
		}
	}
	return plan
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

func lotKeyLess(a, b domain.LotKey) bool {
	if a.Vintage != b.Vintage {
		return a.Vintage < b.Vintage
	}
	if a.ProjectID != b.ProjectID {
		return a.ProjectID < b.ProjectID
	}
	return a.CreditID < b.CreditID
}
