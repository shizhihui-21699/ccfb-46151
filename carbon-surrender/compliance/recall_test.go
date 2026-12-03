package compliance

import (
	"strings"
	"testing"
	"time"

	"carbon-surrender/domain"
)

// 履约期结束 15 个工作日后, 仍处"待抵销"的 CCER 应被自动召回。
func TestRecallStalePendingCCER(t *testing.T) {
	// 2023 年度截止 2024-12-31; 召回阈值约在 2025-01 月中下旬。
	cur := time.Date(2024, 12, 20, 0, 0, 0, 0, time.Local)
	clock := func() time.Time { return cur }
	svc, reg := newTestService(t, clock)

	_ = reg.OpenAccount("E1", "电厂1", "G1")
	_, _ = svc.OpenObligation("E1", 2023, 1_000_000)
	grantCCER(t, svc, reg, "E1", "C1", 40_000, "OTHER")
	lot := ccerLot("C1")

	// 发起待抵销但不审核。
	if _, err := svc.Surrender("E1", 2023, "S1"); err != nil {
		t.Fatal(err)
	}
	obl, _ := svc.GetObligation("E1", 2023)
	if len(obl.PendingCCERRequests) != 1 {
		t.Fatalf("应有1笔待抵销, got %d", len(obl.PendingCCERRequests))
	}

	// 截止日前调用: 不到召回时点, 无动作。
	if recalled, err := svc.RecallStalePendingCCER(2023); err != nil || recalled != nil {
		t.Fatalf("未到召回时点不应动作: recalled=%v err=%v", recalled, err)
	}

	// 时钟推进到截止日后 17 天以上, 触发自动召回。
	cur = time.Date(2025, 1, 25, 0, 0, 0, 0, time.Local)
	recalled, err := svc.RecallStalePendingCCER(2023)
	if err != nil {
		t.Fatal(err)
	}
	if len(recalled) != 1 {
		t.Fatalf("应召回1笔, got %d", len(recalled))
	}
	bs, _ := reg.Balances("E1")
	var avail domain.Quantity
	for _, b := range bs {
		if b.Lot == lot && b.Bucket == domain.BucketAvailable {
			avail = b.Amount
		}
	}
	if avail != 40_000 {
		t.Fatalf("召回后可用应为40000, got %d", avail)
	}
	obl, _ = svc.GetObligation("E1", 2023)
	if len(obl.PendingCCERRequests) != 0 {
		t.Fatal("待抵销申请应清空")
	}
}

// 更正后 CCER 超过新 5% 上限: 系统不擅自动账, 但在更正留痕中标警。
func TestCorrection_CCERCapShrinkWarning(t *testing.T) {
	now := time.Date(2024, 11, 1, 0, 0, 0, 0, time.Local)
	svc, reg := newTestService(t, func() time.Time { return now })
	_ = reg.OpenAccount("E1", "电厂1", "G1")

	// 初始义务 100 万 -> CCER 上限 5 万; 准备足额 CEA + 5 万 CCER。
	_, _ = svc.OpenObligation("E1", 2023, 1_000_000)
	_, _ = reg.PreAllocate("E1", 2023, 950_000, "PRE", "")
	grantCCER(t, svc, reg, "E1", "C1", 50_000, "OTHER")

	if _, err := svc.Surrender("E1", 2023, "S1"); err != nil {
		t.Fatal(err)
	}
	obl, _ := svc.GetObligation("E1", 2023)
	reqs := make([]string, 0, len(obl.PendingCCERRequests))
	for id := range obl.PendingCCERRequests {
		reqs = append(reqs, id)
	}
	for _, id := range reqs {
		if _, err := svc.ApproveCCER("E1", 2023, id); err != nil {
			t.Fatal(err)
		}
	}

	// 更正下调到 50 万: 新 CCER 上限仅 2.5 万, 已注销 5 万超限。
	corr, err := svc.CorrectVerifiedEmissions("E1", 2023, 500_000, "NOTICE-SHRINK")
	if err != nil {
		t.Fatal(err)
	}
	obl, _ = svc.GetObligation("E1", 2023)
	foundWarn := false
	for _, c := range obl.Corrections {
		if strings.Contains(c.RecalcSummary, "超过新上限") {
			foundWarn = true
		}
	}
	if !foundWarn {
		t.Fatalf("应在更正留痕中标注 CCER 超限, summary=%+v", obl.Corrections)
	}
	_ = corr
}
