package policy

import (
	"testing"
	"time"

	"carbon-surrender/domain"
)

func TestCCERCap(t *testing.T) {
	p := Default2023Policy()
	cases := []struct {
		payable domain.Quantity
		want    domain.Quantity
	}{
		{1_000_000, 50_000}, // 整 5%
		{1_000_030, 50_001}, // 1_000_030*500/10000 = 50_001(整数截断)
		{199, 9},            // 199*5% = 9.95 -> 9
		{0, 0},
		{-10, 0},
	}
	for _, c := range cases {
		if got := p.CCERCap(c.payable); got != c.want {
			t.Errorf("CCERCap(%d) = %d, want %d", c.payable, got, c.want)
		}
	}
}

func TestIsCCEREligible_NewCCER(t *testing.T) {
	p := Default2023Policy()
	now := time.Date(2024, 11, 1, 0, 0, 0, 0, time.Local)

	base := domain.CCERLotInfo{
		ProjectID:      "P1",
		CreditID:       "C1",
		Methodology:    "并网海上风电",
		ProjectOwnerID: "OTHER",
		StartDate:      time.Date(2021, 3, 1, 0, 0, 0, 0, time.Local),
		CreditPeriodOn: time.Date(2022, 1, 1, 0, 0, 0, 0, time.Local),
		IssuedAt:       time.Date(2024, 6, 1, 0, 0, 0, 0, time.Local),
	}

	t.Run("合格新CCER", func(t *testing.T) {
		if ok, _ := p.IsCCEREligible(base, "E1", now); !ok {
			t.Fatal("应判定合格")
		}
	})

	t.Run("计入期恰好2020-09-22当日不合格", func(t *testing.T) {
		lot := base
		lot.CreditPeriodOn = p.MinCreditPeriodOn // 等于下界, 规则要求"之后"
		if ok, reason := p.IsCCEREligible(lot, "E1", now); ok {
			t.Fatalf("当日应不合格, reason=%s", reason)
		}
	})

	t.Run("计入期早于2020-09-22不合格", func(t *testing.T) {
		lot := base
		lot.CreditPeriodOn = time.Date(2020, 9, 21, 0, 0, 0, 0, time.Local)
		if ok, _ := p.IsCCEREligible(lot, "E1", now); ok {
			t.Fatal("应不合格")
		}
	})

	t.Run("新市场启动前签发不合格", func(t *testing.T) {
		lot := base
		lot.IssuedAt = p.NewCCERMarketStart.AddDate(0, 0, -1)
		if ok, _ := p.IsCCEREligible(lot, "E1", now); ok {
			t.Fatal("应不合格")
		}
	})

	t.Run("方法学白名单外不合格", func(t *testing.T) {
		lot := base
		lot.Methodology = "并网光伏发电"
		if ok, _ := p.IsCCEREligible(lot, "E1", now); ok {
			t.Fatal("应不合格")
		}
	})

	t.Run("自有项目CCER不得抵销自身", func(t *testing.T) {
		if ok, _ := p.IsCCEREligible(base, "OTHER", now); ok {
			t.Fatal("业主自身使用应被拒绝")
		}
		// 别的企业持有同一批次则合格
		if ok, _ := p.IsCCEREligible(base, "E1", now); !ok {
			t.Fatal("非业主企业应合格")
		}
	})
}

func TestIsCCEREligible_Legacy(t *testing.T) {
	p23 := Default2023Policy()
	p24 := Default2024Policy()
	legacy := domain.CCERLotInfo{
		CreditID: "OLD1", Legacy: true, Methodology: "旧方法学",
		CreditPeriodOn: time.Date(2015, 1, 1, 0, 0, 0, 0, time.Local),
		IssuedAt:       time.Date(2016, 1, 1, 0, 0, 0, 0, time.Local),
	}

	t.Run("2023年度期限内旧CCER合格", func(t *testing.T) {
		now := time.Date(2024, 12, 1, 0, 0, 0, 0, time.Local)
		if ok, _ := p23.IsCCEREligible(legacy, "E1", now); !ok {
			t.Fatal("应合格")
		}
	})

	t.Run("2023年度超过受理期限不合格", func(t *testing.T) {
		now := p23.LegacyCCERUseDeadline.Add(time.Second)
		if ok, _ := p23.IsCCEREligible(legacy, "E1", now); ok {
			t.Fatal("超期应不合格")
		}
	})

	t.Run("2024年度不接受旧CCER", func(t *testing.T) {
		now := time.Date(2025, 6, 1, 0, 0, 0, 0, time.Local)
		if ok, _ := p24.IsCCEREligible(legacy, "E1", now); ok {
			t.Fatal("2024 年度旧 CCER 应被拒")
		}
	})
}

func TestIsCEAVintageUsable(t *testing.T) {
	cases := []struct {
		vintage, target int
		want            bool
	}{
		{2022, 2023, true},  // 上年结转
		{2023, 2023, true},  // 当年
		{2024, 2023, false}, // 借用未来年度, 禁止
		{2020, 2024, true},  // 多年结转
	}
	for _, c := range cases {
		if got := IsCEAVintageUsable(c.vintage, c.target); got != c.want {
			t.Errorf("vintage=%d target=%d got %v want %v", c.vintage, c.target, got, c.want)
		}
	}
}
