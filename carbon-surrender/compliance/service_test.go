package compliance

import (
	"errors"
	"testing"
	"time"

	"carbon-surrender/domain"
	"carbon-surrender/policy"
	"carbon-surrender/registry"
)

func newTestService(t *testing.T, clock func() time.Time) (*Service, *registry.Registry) {
	t.Helper()
	reg := registry.New()
	pols := policy.NewRegistry(policy.Default2023Policy(), policy.Default2024Policy())
	svc := NewService(reg, pols)
	svc.SetClock(clock)
	// registry 包时钟也固定(同文件内的 nowFunc)。
	restore := registry.SetClock(clock)
	t.Cleanup(restore)
	return svc, reg
}

func ccerLot(id string) domain.LotKey {
	return domain.LotKey{Asset: domain.AssetCCER, Vintage: 2024, ProjectID: "P-" + id, CreditID: id}
}

// grantCCER 测试辅助: 给企业账户注入一批合格 CCER 并登记批次属性。
func grantCCER(t *testing.T, svc *Service, reg *registry.Registry, entity, creditID string, qty domain.Quantity, owner string) {
	t.Helper()
	lot := ccerLot(creditID)
	info := domain.CCERLotInfo{
		ProjectID:      "P-" + creditID,
		CreditID:       creditID,
		Methodology:    "并网海上风电",
		ProjectOwnerID: owner,
		StartDate:      time.Date(2021, 3, 1, 0, 0, 0, 0, time.Local),
		CreditPeriodOn: time.Date(2022, 1, 1, 0, 0, 0, 0, time.Local),
		IssuedAt:       time.Date(2024, 6, 1, 0, 0, 0, 0, time.Local),
	}
	if err := reg.RegisterCCERLot(entity, info); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.CreditFromExternal(entity, lot, qty, "BUY-"+creditID, "交易所购入CCER划入"); err != nil {
		t.Fatal(err)
	}
}

// 全链路: 两批配额到账 + CCER + 挂单冻结, 试算 -> 清缴 -> 审核 -> 办结。
func TestEndToEnd_SurrenderWorkflow(t *testing.T) {
	now := time.Date(2024, 11, 1, 0, 0, 0, 0, time.Local)
	svc, reg := newTestService(t, func() time.Time { return now })

	_ = reg.OpenAccount("E1", "电厂1", "G1")
	_ = reg.OpenAccount("E2", "电厂2", "G1")

	// 履约通知书: 应清缴 100 万吨。
	obl, err := svc.OpenObligation("E1", 2023, 1_000_000)
	if err != nil {
		t.Fatal(err)
	}

	// 第一批: 预分配 90 万。
	if _, err := reg.PreAllocate("E1", 2023, 900_000, "PRE-2023", ""); err != nil {
		t.Fatal(err)
	}
	// 上年结转 5 万。
	if _, err := reg.PreAllocate("E1", 2022, 50_000, "PRE-2022", ""); err != nil {
		t.Fatal(err)
	}
	// 第二批: 核定补发 8 万(少补)。
	if _, err := svc.ApplyFinalAdjust("E1", 2023, 80_000, "FIN-1", "核定补发"); err != nil {
		t.Fatal(err)
	}
	// 合格 CCER 8 万(上限 5 万)。
	grantCCER(t, svc, reg, "E1", "C1", 80_000, "OTHER")

	// 挂单冻结 10 万 —— 截止日前不可用于清缴。
	cea2023 := domain.LotKey{Asset: domain.AssetCEA, Vintage: 2023}
	if _, err := reg.FreezeForOrder("E1", cea2023, 100_000, "ORD-1"); err != nil {
		t.Fatal(err)
	}

	// 试算: 可用 CEA = 90+5+8-10 = 93 万; CCER 上限 5 万; 义务 100 万 -> 缺口 2 万。
	plan, err := svc.TrialBalance("E1", 2023)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Gap != 20_000 {
		t.Fatalf("试算缺口=%d want 20000, reason=%s", plan.Gap, plan.GapReason)
	}

	// 集团内 E2 划转 3 万给 E1 补缺(与挂单并发也由锁序保证安全)。
	if _, err := reg.PreAllocate("E2", 2023, 100_000, "PRE-E2", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.GroupTransfer("E2", "E1", cea2023, 30_000, "GT-1"); err != nil {
		t.Fatal(err)
	}

	// 再试算: 可用 96 万 + CCER 5 万 = 101 万 >= 100 万, 无缺口。
	plan, err = svc.TrialBalance("E1", 2023)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Gap != 0 {
		t.Fatalf("划转后缺口应为0, got %d (%s)", plan.Gap, plan.GapReason)
	}
	if plan.CCERPlanned != 50_000 {
		t.Fatalf("CCER 拟用=%d want 50000", plan.CCERPlanned)
	}

	// 执行清缴。
	res, err := svc.Surrender("E1", 2023, "SURR-1")
	if err != nil {
		t.Fatal(err)
	}
	if res.Completed {
		t.Fatal("CCER 尚待省级审核, 此刻不应判定办结")
	}
	if len(res.CCERRequests) != 1 {
		t.Fatalf("应发起1笔待抵销申请, got %d", len(res.CCERRequests))
	}

	// 省级审核通过 CCER。
	if _, err := svc.ApproveCCER("E1", 2023, res.CCERRequests[0]); err != nil {
		t.Fatal(err)
	}
	obl, _ = svc.GetObligation("E1", 2023)
	if obl.Status != StatusCompleted {
		t.Fatalf("审核通过后应办结, status=%s", obl.Status)
	}
	if obl.SurrenderedCEA+obl.SurrenderedCCER < 1_000_000 {
		t.Fatalf("清缴总量不足: cea=%d ccer=%d", obl.SurrenderedCEA, obl.SurrenderedCCER)
	}
	if obl.SurrenderedCCER != 50_000 {
		t.Fatalf("CCER 清缴=%d want 50000", obl.SurrenderedCCER)
	}
	if err := reg.VerifyInvariant(); err != nil {
		t.Fatal(err)
	}
}

// 核查更正: 排放量下调, 多清缴的 CEA 退回; 上调则重新打开并暴露缺口。
func TestCorrection_Recalc(t *testing.T) {
	now := time.Date(2024, 11, 1, 0, 0, 0, 0, time.Local)
	svc, reg := newTestService(t, func() time.Time { return now })
	_ = reg.OpenAccount("E1", "电厂1", "G1")

	if _, err := svc.OpenObligation("E1", 2023, 1_000_000); err != nil {
		t.Fatal(err)
	}
	cea2023 := domain.LotKey{Asset: domain.AssetCEA, Vintage: 2023}
	if _, err := reg.PreAllocate("E1", 2023, 1_000_000, "PRE", ""); err != nil {
		t.Fatal(err)
	}
	// 全额 CEA 清缴并办结。
	res, err := svc.Surrender("E1", 2023, "S1")
	if err != nil {
		t.Fatal(err)
	}
	if !res.Completed {
		t.Fatal("应办结")
	}
	surrBefore := oblSurrendered(t, svc, "E1", 2023)

	// 更正: 排放量 100 万 -> 90 万。
	corr, err := svc.CorrectVerifiedEmissions("E1", 2023, 900_000, "NOTICE-DOWN-1")
	if err != nil {
		t.Fatal(err)
	}
	if corr.NewGap != 0 {
		t.Fatalf("下调后缺口应为0, got %d", corr.NewGap)
	}
	obl, _ := svc.GetObligation("E1", 2023)
	if obl.SurrenderedCEA != 900_000 {
		t.Fatalf("应退回10万, 已缴CEA=%d", obl.SurrenderedCEA)
	}
	// 退回的配额回到可用桶。
	avail := balanceOf(t, reg, "E1", cea2023, domain.BucketAvailable)
	if avail != 100_000 {
		t.Fatalf("退回后可用=%d want 100000", avail)
	}
	if len(obl.Corrections) != 1 || obl.Corrections[0].NewEmissions != 900_000 {
		t.Fatal("更正留痕缺失")
	}

	// 退回的 10 万吨被挂单冻结(截止日前冻结部分不可用于清缴),
	// 这样上调义务时才能真实暴露缺口。
	if _, err := reg.FreezeForOrder("E1", cea2023, 100_000, "ORD-RETURNED"); err != nil {
		t.Fatal(err)
	}

	// 再更正: 90 万 -> 95 万(上调), 义务应重新打开且缺口 5 万。
	corr, err = svc.CorrectVerifiedEmissions("E1", 2023, 950_000, "NOTICE-UP-1")
	if err != nil {
		t.Fatal(err)
	}
	if !corr.StatusChanged {
		t.Fatal("上调应触发状态翻转")
	}
	if corr.NewGap != 50_000 {
		t.Fatalf("上调后缺口=%d want 50000", corr.NewGap)
	}
	obl, _ = svc.GetObligation("E1", 2023)
	if obl.Status != StatusOpen {
		t.Fatalf("上调后状态应为OPEN, got %s", obl.Status)
	}
	_ = surrBefore
	if err := reg.VerifyInvariant(); err != nil {
		t.Fatal(err)
	}
}

// 截止日后拒绝新清缴; 扫描将未足额义务置 OVERDUE。
func TestDeadlineAndScan(t *testing.T) {
	cur := time.Date(2024, 11, 1, 0, 0, 0, 0, time.Local)
	clock := func() time.Time { return cur }
	svc, reg := newTestService(t, clock)
	_ = reg.OpenAccount("E1", "电厂1", "G1")
	_, _ = svc.OpenObligation("E1", 2023, 1_000_000)
	_, _ = reg.PreAllocate("E1", 2023, 800_000, "PRE", "")

	// 时间跳到截止日后。
	cur = time.Date(2025, 1, 1, 0, 0, 0, 0, time.Local)
	if _, err := svc.Surrender("E1", 2023, "LATE"); !errors.Is(err, domain.ErrDeadlinePassed) {
		t.Fatalf("截止日后清缴应拒绝, got %v", err)
	}
	reports, err := svc.RunComplianceScan()
	if err != nil {
		t.Fatal(err)
	}
	if len(reports) != 1 || reports[0].Status != StatusOverdue {
		t.Fatalf("应扫出1条OVERDUE, got %+v", reports)
	}
	if reports[0].Gap != 200_000 {
		t.Fatalf("缺口=%d want 200000", reports[0].Gap)
	}
}

// ApproveCCER 必须凭已登记的待抵销申请单; 无单号/未知单号一律拒绝,
// 这是"CCER 不得绕过全国履约抵销申请直接注销"在应用层的强制点。
func TestApproveCCER_RejectsUnknownRequest(t *testing.T) {
	now := time.Date(2024, 11, 1, 0, 0, 0, 0, time.Local)
	svc, reg := newTestService(t, func() time.Time { return now })
	_ = reg.OpenAccount("E1", "电厂1", "G1")
	_, _ = svc.OpenObligation("E1", 2023, 1_000_000)

	if _, err := svc.ApproveCCER("E1", 2023, "REQ-NEVER-EXIST"); !errors.Is(err, domain.ErrUnknownLot) {
		t.Fatalf("无申请单的审核注销应拒绝, got %v", err)
	}
}

func oblSurrendered(t *testing.T, svc *Service, entity string, year int) domain.Quantity {
	t.Helper()
	obl, err := svc.GetObligation(entity, year)
	if err != nil {
		t.Fatal(err)
	}
	return obl.SurrenderedTotal()
}

func balanceOf(t *testing.T, reg *registry.Registry, entity string, lot domain.LotKey, bucket domain.Bucket) domain.Quantity {
	t.Helper()
	bs, err := reg.Balances(entity)
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range bs {
		if b.Lot == lot && b.Bucket == bucket {
			return b.Amount
		}
	}
	return 0
}
