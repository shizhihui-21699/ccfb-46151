// Command demo 用一条完整业务时间线演示配额清缴服务的全部关键能力,
// 对应碳资产部门在一个履约周期内遇到的每个难点。
package main

import (
	"fmt"
	"time"

	"carbon-surrender/compliance"
	"carbon-surrender/domain"
	"carbon-surrender/engine"
	"carbon-surrender/policy"
	"carbon-surrender/registry"
)

func main() {
	// 时钟固定在 2024 履约窗口内, 保证演示可复现。
	now := time.Date(2024, 11, 15, 10, 0, 0, 0, time.Local)
	clock := func() time.Time { return now }

	reg := registry.New()
	registry.SetClock(clock)
	pols := policy.NewRegistry(policy.Default2023Policy(), policy.Default2024Policy())
	svc := compliance.NewService(reg, pols)
	svc.SetClock(clock)

	const (
		plantA = "PLANT-A" // 集团内电厂A
		plantB = "PLANT-B" // 集团内电厂B
		group  = "GROUP-1"
	)
	must(reg.OpenAccount(plantA, "甲电厂", group))
	must(reg.OpenAccount(plantB, "乙电厂", group))

	line("1. 履约通知书: 甲电厂 2023 年度经核查排放 1,000,000 吨")
	obl, err := svc.OpenObligation(plantA, 2023, 1_000_000)
	must(err)
	fmt.Printf("   义务 %s, 截止日 %s, 应清缴 %d 吨\n", obl.ID, obl.Deadline.Format("2006-01-02"), obl.VerifiedEmissions)

	line("2. 第一批配额到账: 预分配 850,000 吨; 另含上年结转 60,000 吨")
	_, err = reg.PreAllocate(plantA, 2023, 850_000, "PRE-2023-A", "省级预分配数据表")
	must(err)
	_, err = reg.PreAllocate(plantA, 2022, 60_000, "PRE-2022-CARRY", "上年结转")
	must(err)

	line("3. 第二批配额到账(核定多退少补): 补发 70,000 吨")
	res, err := svc.ApplyFinalAdjust(plantA, 2023, 70_000, "FINAL-A", "核定应发量调整")
	must(err)
	fmt.Printf("   补发=%d 扣回=%d 欠缴=%d\n", res.Entry.Quantity, res.ClawedBack, res.Debt)

	line("4. 甲电厂在交易所挂单卖出 120,000 吨 -> 冻结, 截止日前不计入可清缴资源")
	cea2023 := domain.LotKey{Asset: domain.AssetCEA, Vintage: 2023}
	_, err = reg.FreezeForOrder(plantA, cea2023, 120_000, "ORDER-A-001")
	must(err)

	line("5. 购入两批 CCER: 一批合格(海上风电/计入期2022年), 一批不合格(计入期2019年)")
	goodLot := domain.LotKey{Asset: domain.AssetCCER, Vintage: 2024, ProjectID: "P-OFFSHORE", CreditID: "CCER-GOOD"}
	badLot := domain.LotKey{Asset: domain.AssetCCER, Vintage: 2024, ProjectID: "P-OLDWIND", CreditID: "CCER-BAD"}
	must(reg.RegisterCCERLot(plantA, domain.CCERLotInfo{
		ProjectID: "P-OFFSHORE", CreditID: "CCER-GOOD", Methodology: "并网海上风电",
		ProjectOwnerID: "OTHER-OWNER",
		StartDate:      time.Date(2021, 3, 1, 0, 0, 0, 0, time.Local),
		CreditPeriodOn: time.Date(2022, 1, 1, 0, 0, 0, 0, time.Local),
		IssuedAt:       time.Date(2024, 6, 1, 0, 0, 0, 0, time.Local),
	}))
	must(reg.RegisterCCERLot(plantA, domain.CCERLotInfo{
		ProjectID: "P-OLDWIND", CreditID: "CCER-BAD", Methodology: "并网海上风电",
		ProjectOwnerID: "OTHER-OWNER",
		StartDate:      time.Date(2018, 1, 1, 0, 0, 0, 0, time.Local),
		CreditPeriodOn: time.Date(2019, 6, 1, 0, 0, 0, 0, time.Local), // 早于 2020-09-22
		IssuedAt:       time.Date(2024, 6, 1, 0, 0, 0, 0, time.Local),
	}))
	_, err = reg.CreditFromExternal(plantA, goodLot, 80_000, "BUY-GOOD", "CCER交易系统购入")
	must(err)
	_, err = reg.CreditFromExternal(plantA, badLot, 30_000, "BUY-BAD", "CCER交易系统购入")
	must(err)

	line("6. 首次试算(挂单冻结 + CCER 5% 上限 + 资格过滤同时生效)")
	plan, err := svc.TrialBalance(plantA, 2023)
	must(err)
	printPlan(plan)

	line("7. 集团内调度: 乙电厂先获得配额, 再划转 90,000 吨给甲电厂补缺")
	_, err = reg.PreAllocate(plantB, 2023, 200_000, "PRE-B", "")
	must(err)
	_, err = reg.GroupTransfer(plantB, plantA, cea2023, 90_000, "GT-B2A-001")
	must(err)

	line("8. 再次试算: 划转后应可足额")
	plan, err = svc.TrialBalance(plantA, 2023)
	must(err)
	printPlan(plan)
	if plan.Gap != 0 {
		panic("演示预期划转后无缺口")
	}

	line("9. 执行清缴: CEA 直接注销, CCER 进入'待抵销'等省级审核")
	surr, err := svc.Surrender(plantA, 2023, "SURRENDER-A-2023")
	must(err)
	fmt.Printf("   CEA清缴=%d  CCER拟抵销=%d(待审核)  办结=%v\n",
		surr.Plan.CEAPlanned, surr.Plan.CCERPlanned, surr.Completed)

	line("10. 省级审核通过待抵销 CCER, 正式注销并办结")
	for _, reqID := range surr.CCERRequests {
		_, err = svc.ApproveCCER(plantA, 2023, reqID)
		must(err)
	}
	obl, _ = svc.GetObligation(plantA, 2023)
	fmt.Printf("   义务状态=%s  已缴CEA=%d  已抵销CCER=%d\n",
		obl.Status, obl.SurrenderedCEA, obl.SurrenderedCCER)

	line("11. 监督执法更正核查数据: 1,000,000 -> 940,000 吨, 触发重算")
	// 先制造可用资源: 撤回挂单释放冻结配额, 观察更正后多缴退回。
	_, err = reg.UnfreezeOrder(plantA, cea2023, 120_000, "ORDER-A-001")
	must(err)
	corr, err := svc.CorrectVerifiedEmissions(plantA, 2023, 940_000, "MEE-CORRECT-2024-001")
	must(err)
	fmt.Printf("   义务变动 %d 吨, 重算新缺口=%d, 状态翻转=%v\n", corr.Delta, corr.NewGap, corr.StatusChanged)
	fmt.Printf("   退回分录数=%d\n", len(corr.ReleasedEntries))
	obl, _ = svc.GetObligation(plantA, 2023)
	fmt.Printf("   更正后已缴CEA=%d CCER=%d, 更正留痕 %d 条\n",
		obl.SurrenderedCEA, obl.SurrenderedCCER, len(obl.Corrections))

	line("12. 履约扫描: 全集团义务风险一览")
	reports, err := svc.RunComplianceScan()
	must(err)
	for _, rp := range reports {
		fmt.Printf("   %s %d年度 状态=%s 应缴=%d 已缴=%d 待抵销=%d 缺口=%d 距截止=%d天\n",
			rp.EntityID, rp.Year, rp.Status, rp.Payable, rp.Surrendered, rp.PendingCCER, rp.Gap, rp.DaysToDeadline)
	}

	line("13. 账本自检: 从不可变分录重放, 与在线余额核对")
	must(reg.VerifyInvariant())
	fmt.Printf("   账本共 %d 条分录, 重放与在线余额完全一致 ✓\n", len(reg.Ledger()))
}

func line(title string) {
	fmt.Printf("\n—— %s\n", title)
}

func printPlan(plan engine.Plan) {
	fmt.Printf("   应清缴=%d  CCER上限(5%%)=%d  拟用CCER=%d(含待抵销=%d)  拟用CEA=%d  缺口=%d\n",
		plan.Payable, plan.CCERCap, plan.CCERPlanned, plan.CCERIncludingPending, plan.CEAPlanned, plan.Gap)
	for _, l := range plan.Lines {
		switch l.Asset {
		case domain.AssetCEA:
			fmt.Printf("     · CEA %d吨 (vintage %d) — %s\n", l.Amount, l.Lot.Vintage, l.Reason)
		case domain.AssetCCER:
			fmt.Printf("     · CCER %d吨 (批次 %s) — %s\n", l.Amount, l.Lot.CreditID, l.Reason)
		}
	}
	for _, bad := range plan.IneligibleCCER {
		fmt.Printf("     · 不合格CCER批次 %s %d吨被排除: %s\n", bad.CreditID, bad.Amount, bad.Reason)
	}
	if plan.Gap > 0 {
		fmt.Printf("   ⚠ 缺口原因: %s\n", plan.GapReason)
	}
}

func must(err error) {
	if err != nil {
		panic(err)
	}
}
