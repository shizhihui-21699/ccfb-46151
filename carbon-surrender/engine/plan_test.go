package engine

import (
	"testing"
	"time"

	"carbon-surrender/domain"
	"carbon-surrender/policy"
)

var testNow = time.Date(2024, 11, 1, 0, 0, 0, 0, time.Local)

func ceaLot(vintage int) domain.LotKey {
	return domain.LotKey{Asset: domain.AssetCEA, Vintage: vintage}
}

func ccerLot(creditID string) domain.LotKey {
	return domain.LotKey{Asset: domain.AssetCCER, Vintage: 2024, ProjectID: "P-" + creditID, CreditID: creditID}
}

func eligibleCCER(creditID string, qty domain.Quantity, owner string) CCERHolding {
	return CCERHolding{
		Lot: ccerLot(creditID),
		Info: domain.CCERLotInfo{
			ProjectID:      "P-" + creditID,
			CreditID:       creditID,
			Methodology:    "并网海上风电",
			ProjectOwnerID: owner,
			CreditPeriodOn: time.Date(2022, 1, 1, 0, 0, 0, 0, time.Local),
			IssuedAt:       time.Date(2024, 6, 1, 0, 0, 0, 0, time.Local),
		},
		Available: qty,
	}
}

// 场景1: 配额足够, CCER 仅在上限内使用, 无缺口。
func TestBuild_CCERCapAndCEAFill(t *testing.T) {
	p := policy.Default2023Policy()
	in := Input{
		EntityID:          "E1",
		ComplianceYear:    2023,
		VerifiedEmissions: 1_000_000,
		CEA: []CEAHolding{
			{Lot: ceaLot(2022), Vintage: 2022, Available: 100_000}, // 上年结转, 应先用
			{Lot: ceaLot(2023), Vintage: 2023, Available: 900_000},
		},
		CCER: []CCERHolding{eligibleCCER("C1", 200_000, "OTHER")}, // 持 20 万, 上限只让用 5 万
		Now:  testNow,
	}
	plan := Build(in, p)

	if plan.CCERCap != 50_000 {
		t.Fatalf("CCERCap=%d want 50000", plan.CCERCap)
	}
	if plan.CCERPlanned != 50_000 {
		t.Fatalf("CCERPlanned=%d want 50000", plan.CCERPlanned)
	}
	if plan.CEAPlanned != 950_000 {
		t.Fatalf("CEAPlanned=%d want 950000", plan.CEAPlanned)
	}
	if plan.Gap != 0 {
		t.Fatalf("Gap=%d want 0", plan.Gap)
	}
	// 结转配额优先: 第一条 CEA 明细应是 2022 vintage 且全额 10 万。
	var firstCEA *PlanLine
	for i := range plan.Lines {
		if plan.Lines[i].Asset == domain.AssetCEA {
			firstCEA = &plan.Lines[i]
			break
		}
	}
	if firstCEA == nil || firstCEA.Lot.Vintage != 2022 || firstCEA.Amount != 100_000 {
		t.Fatalf("结转配额未优先动用: %+v", firstCEA)
	}
}

// 场景2: 冻结挂单的配额不进引擎; 可用不足 -> 缺口; 未来年度配额不可借用。
func TestBuild_FrozenExcludedAndFutureVintageBorrow(t *testing.T) {
	p := policy.Default2023Policy()
	in := Input{
		EntityID:          "E1",
		ComplianceYear:    2023,
		VerifiedEmissions: 1_000_000,
		CEA: []CEAHolding{
			{Lot: ceaLot(2023), Vintage: 2023, Available: 600_000},
			{Lot: ceaLot(2024), Vintage: 2024, Available: 300_000}, // 未来年度: 禁止借用
		},
		// 挂单冻结的 20 万吨根本不出现在 Input(由服务层按桶过滤),
		// 这里通过缺失来模拟, 并断言缺口体现冻结的影响。
		Now: testNow,
	}
	plan := Build(in, p)
	if plan.Gap != 400_000 {
		t.Fatalf("Gap=%d want 400000 (未来年度30万吨不可借用)", plan.Gap)
	}
	if plan.GapReason == "" {
		t.Fatal("缺口原因不应为空")
	}
}

// 场景3: 待抵销 CCER 占用 5% 上限, 新动用空间被压缩。
func TestBuild_PendingCCEROccupiesCap(t *testing.T) {
	p := policy.Default2023Policy()
	in := Input{
		EntityID:          "E1",
		ComplianceYear:    2023,
		VerifiedEmissions: 1_000_000,
		PendingCCER:       30_000, // 已承诺 3 万
		CEA: []CEAHolding{
			{Lot: ceaLot(2023), Vintage: 2023, Available: 1_000_000},
		},
		CCER: []CCERHolding{eligibleCCER("C1", 50_000, "OTHER")},
		Now:  testNow,
	}
	plan := Build(in, p)
	if plan.CCERPlanned != 20_000 {
		t.Fatalf("CCERPlanned=%d want 20000 (5万上限-3万待抵销)", plan.CCERPlanned)
	}
	if plan.CCERIncludingPending != 50_000 {
		t.Fatalf("CCER总承诺=%d want 50000", plan.CCERIncludingPending)
	}
}

// 场景4: 不合格 CCER 进 IneligibleCCER 且不参与方案。
func TestBuild_IneligibleCCERFiltered(t *testing.T) {
	p := policy.Default2023Policy()
	bad := eligibleCCER("BAD", 50_000, "OTHER")
	bad.Info.CreditPeriodOn = time.Date(2019, 1, 1, 0, 0, 0, 0, time.Local) // 计入期太早
	in := Input{
		EntityID:          "E1",
		ComplianceYear:    2023,
		VerifiedEmissions: 1_000_000,
		CEA: []CEAHolding{
			{Lot: ceaLot(2023), Vintage: 2023, Available: 1_000_000},
		},
		CCER: []CCERHolding{bad},
		Now:  testNow,
	}
	plan := Build(in, p)
	if plan.CCERPlanned != 0 {
		t.Fatalf("不合格CCER不得动用, got %d", plan.CCERPlanned)
	}
	if len(plan.IneligibleCCER) != 1 || plan.IneligibleCCER[0].CreditID != "BAD" {
		t.Fatalf("应记录1条不合格批次, got %+v", plan.IneligibleCCER)
	}
}

// 场景5: 确定性 —— 同样输入两次, 方案明细顺序与数量完全一致。
func TestBuild_Deterministic(t *testing.T) {
	p := policy.Default2023Policy()
	in := Input{
		EntityID:          "E1",
		ComplianceYear:    2023,
		VerifiedEmissions: 1_000_000,
		CEA: []CEAHolding{
			{Lot: ceaLot(2021), Vintage: 2021, Available: 10_000},
			{Lot: ceaLot(2022), Vintage: 2022, Available: 20_000},
			{Lot: ceaLot(2023), Vintage: 2023, Available: 970_000},
		},
		CCER: []CCERHolding{
			eligibleCCER("C2", 10_000, "OTHER"),
			eligibleCCER("C1", 10_000, "OTHER"),
		},
		Now: testNow,
	}
	a := Build(in, p)
	b := Build(in, p)
	if len(a.Lines) != len(b.Lines) {
		t.Fatal("两次方案行数不同")
	}
	for i := range a.Lines {
		if a.Lines[i] != b.Lines[i] {
			t.Fatalf("第%d行不确定: %+v != %+v", i, a.Lines[i], b.Lines[i])
		}
	}
}
