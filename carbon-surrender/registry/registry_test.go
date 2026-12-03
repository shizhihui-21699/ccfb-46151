package registry

import (
	"errors"
	"sync"
	"testing"

	"carbon-surrender/domain"
)

func ceaLot(vintage int) domain.LotKey {
	return domain.LotKey{Asset: domain.AssetCEA, Vintage: vintage}
}

func TestPreAllocateAndClawback(t *testing.T) {
	r := New()
	if err := r.OpenAccount("E1", "电厂1", "G1"); err != nil {
		t.Fatal(err)
	}

	if _, err := r.PreAllocate("E1", 2023, 1_000_000, "PRE-1", "预分配"); err != nil {
		t.Fatal(err)
	}
	// 幂等: 同单据重投不重复入账。
	if _, err := r.PreAllocate("E1", 2023, 1_000_000, "PRE-1", "预分配"); err != nil {
		t.Fatal(err)
	}
	bal := mustBalance(t, r, "E1", ceaLot(2023), domain.BucketAvailable)
	if bal != 1_000_000 {
		t.Fatalf("预分配后余额=%d want 1000000", bal)
	}

	// 核定少补 +200_000。
	if _, err := r.FinalAdjust("E1", 2023, 200_000, "FIN-1", "核定补发"); err != nil {
		t.Fatal(err)
	}
	bal = mustBalance(t, r, "E1", ceaLot(2023), domain.BucketAvailable)
	if bal != 1_200_000 {
		t.Fatalf("补发后余额=%d want 1200000", bal)
	}

	// 核定多退 -300_000, 可用充足。
	res, err := r.FinalAdjust("E1", 2023, -300_000, "FIN-2", "核定扣回")
	if err != nil {
		t.Fatal(err)
	}
	if res.ClawedBack != 300_000 || res.Debt != 0 {
		t.Fatalf("扣回结果=%+v", res)
	}
	bal = mustBalance(t, r, "E1", ceaLot(2023), domain.BucketAvailable)
	if bal != 900_000 {
		t.Fatalf("扣回后余额=%d want 900000", bal)
	}

	// 多退 -1_500_000, 可用不足 -> 欠缴 600_000。
	res, err = r.FinalAdjust("E1", 2023, -1_500_000, "FIN-3", "超额扣回")
	if err != nil {
		t.Fatal(err)
	}
	if res.ClawedBack != 900_000 || res.Debt != 600_000 {
		t.Fatalf("欠缴结果=%+v, want clawed 900000 debt 600000", res)
	}
	bal = mustBalance(t, r, "E1", ceaLot(2023), domain.BucketAvailable)
	if bal != 0 {
		t.Fatalf("扣空后余额=%d want 0", bal)
	}

	if err := r.VerifyInvariant(); err != nil {
		t.Fatalf("账本不变量被破坏: %v", err)
	}
}

func TestFreezeExcludesFromAvailable(t *testing.T) {
	r := New()
	_ = r.OpenAccount("E1", "电厂1", "G1")
	_, _ = r.PreAllocate("E1", 2023, 1_000_000, "PRE-1", "")

	lot := ceaLot(2023)
	if _, err := r.FreezeForOrder("E1", lot, 400_000, "ORD-1"); err != nil {
		t.Fatal(err)
	}
	avail := mustBalance(t, r, "E1", lot, domain.BucketAvailable)
	frozen := mustBalance(t, r, "E1", lot, domain.BucketFrozen)
	if avail != 600_000 || frozen != 400_000 {
		t.Fatalf("冻结后 avail=%d frozen=%d", avail, frozen)
	}
	// 重复挂单通知幂等。
	if _, err := r.FreezeForOrder("E1", lot, 400_000, "ORD-1"); err != nil {
		t.Fatal(err)
	}
	if mustBalance(t, r, "E1", lot, domain.BucketFrozen) != 400_000 {
		t.Fatal("幂等失效: 重复冻结")
	}
	// 撤单解冻。
	if _, err := r.UnfreezeOrder("E1", lot, 400_000, "ORD-1"); err != nil {
		t.Fatal(err)
	}
	if mustBalance(t, r, "E1", lot, domain.BucketAvailable) != 1_000_000 {
		t.Fatal("解冻后余额应恢复 100 万")
	}
}

func TestGroupTransferAndConcurrency(t *testing.T) {
	r := New()
	_ = r.OpenAccount("A", "电厂A", "G1")
	_ = r.OpenAccount("B", "电厂B", "G1")
	_ = r.OpenAccount("X", "集团外", "G2")
	_, _ = r.PreAllocate("A", 2023, 1_000_000, "PA", "")
	_, _ = r.PreAllocate("B", 2023, 100_000, "PB", "")

	lot := ceaLot(2023)
	// 非集团内划转拒绝。
	if _, err := r.GroupTransfer("A", "X", lot, 10, "T-BAD"); !errors.Is(err, domain.ErrAccountNotFound) {
		t.Fatalf("跨集团划转应拒绝, got %v", err)
	}
	// 同企业自转拒绝。
	if _, err := r.GroupTransfer("A", "A", lot, 10, "T-SELF"); !errors.Is(err, domain.ErrSameEntityTransfer) {
		t.Fatalf("自转应拒绝, got %v", err)
	}

	// 并发: A->B 划转 与 B 挂单冻结、A->B 第二笔划转同时发生。
	var wg sync.WaitGroup
	wg.Add(3)
	go func() { defer wg.Done(); _, _ = r.GroupTransfer("A", "B", lot, 300_000, "T1") }()
	go func() { defer wg.Done(); _, _ = r.FreezeForOrder("B", lot, 50_000, "ORD-B1") }()
	go func() { defer wg.Done(); _, _ = r.GroupTransfer("A", "B", lot, 200_000, "T2") }()
	wg.Wait()

	// 总量守恒: A 剩余 50 万; B = 10万+30万+20万 = 60万, 其中 5 万冻结。
	aAvail := mustBalance(t, r, "A", lot, domain.BucketAvailable)
	bAvail := mustBalance(t, r, "B", lot, domain.BucketAvailable)
	bFrozen := mustBalance(t, r, "B", lot, domain.BucketFrozen)
	if aAvail != 500_000 {
		t.Errorf("A 可用=%d want 500000", aAvail)
	}
	if bAvail != 550_000 {
		t.Errorf("B 可用=%d want 550000", bAvail)
	}
	if bFrozen != 50_000 {
		t.Errorf("B 冻结=%d want 50000", bFrozen)
	}
	if err := r.VerifyInvariant(); err != nil {
		t.Fatalf("并发后账本不变量破坏: %v", err)
	}
}

// 超额划转在并发下不得穿透: A 只有 100 万, 100 笔各 20 万的划转只能成功 5 笔量级,
// 且 A 余额永不为负(由 move 的余额校验保证)。
func TestTransferNeverOverdraws(t *testing.T) {
	r := New()
	_ = r.OpenAccount("A", "电厂A", "G1")
	_ = r.OpenAccount("B", "电厂B", "G1")
	_, _ = r.PreAllocate("A", 2023, 1_000_000, "PA", "")
	lot := ceaLot(2023)

	var wg sync.WaitGroup
	errCnt := 0
	var mu sync.Mutex
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			// 每笔唯一单号, 模拟 100 个真实划转请求竞争同一余额池。
			_, err := r.GroupTransfer("A", "B", lot, 200_000, "T-"+itoa(i))
			if err != nil {
				mu.Lock()
				errCnt++
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()

	aAvail := mustBalance(t, r, "A", lot, domain.BucketAvailable)
	bAvail := mustBalance(t, r, "B", lot, domain.BucketAvailable)
	if aAvail < 0 || bAvail > 1_000_000 {
		t.Fatalf("穿透: A=%d B=%d", aAvail, bAvail)
	}
	if aAvail+bAvail != 1_000_000 {
		t.Fatalf("总量不守恒: A=%d B=%d", aAvail, bAvail)
	}
	t.Logf("100 笔竞争中 %d 笔因余额/幂等规则被拒, A 剩余 %d", errCnt, aAvail)
}

func TestCCERPendingSurrenderRecallLifecycle(t *testing.T) {
	r := New()
	_ = r.OpenAccount("E1", "电厂1", "G1")
	lot := domain.LotKey{Asset: domain.AssetCCER, Vintage: 2024, ProjectID: "P1", CreditID: "C1"}
	if err := r.RegisterCCERLot("E1", domain.CCERLotInfo{ProjectID: "P1", CreditID: "C1"}); err != nil {
		t.Fatal(err)
	}
	// CCER 入账走真实业务 API(外部交易系统买入划入)。
	if _, err := r.CreditFromExternal("E1", lot, 50_000, "BUY-1", "购入CCER"); err != nil {
		t.Fatal(err)
	}

	// 发起待抵销 5 万。
	if _, err := r.MarkCCERPending("E1", lot, 50_000, 2023, "REQ-1", ""); err != nil {
		t.Fatal(err)
	}
	if mustBalance(t, r, "E1", lot, domain.BucketAvailable) != 0 {
		t.Fatal("待抵销后可用应为 0")
	}
	if mustBalance(t, r, "E1", lot, domain.BucketPending) != 50_000 {
		t.Fatal("待抵销桶应为 5 万")
	}
	// 待抵销桶余额不足以覆盖超额注销: 申请 6 万但只有 5 万, 必失败。
	if _, err := r.SurrenderCCER("E1", lot, 60_000, 2023, "OBL", "REQ-1"); !errors.Is(err, domain.ErrInsufficientBalance) {
		t.Fatalf("超额注销应失败, got %v", err)
	}
	// 审核通过注销 3 万, 剩余 2 万召回。
	if _, err := r.SurrenderCCER("E1", lot, 30_000, 2023, "OBL-E1-2023", "REQ-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.RecallCCER("E1", lot, 20_000, 2023, "REQ-1", "部分召回"); err != nil {
		t.Fatal(err)
	}
	if mustBalance(t, r, "E1", lot, domain.BucketAvailable) != 20_000 {
		t.Fatal("召回后可用应为 2 万")
	}
	if mustBalance(t, r, "E1", lot, domain.BucketPending) != 0 {
		t.Fatal("待抵销应清零")
	}
	if err := r.VerifyInvariant(); err != nil {
		t.Fatal(err)
	}
}

func mustBalance(t *testing.T, r *Registry, entity string, lot domain.LotKey, bucket domain.Bucket) domain.Quantity {
	t.Helper()
	bs, err := r.Balances(entity)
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

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

// CCER 划入前必须先登记批次属性, 否则拒绝(无法证明抵销资格)。
func TestCreditFromExternal_RequiresLotRegistration(t *testing.T) {
	r := New()
	_ = r.OpenAccount("E1", "电厂1", "G1")
	lot := domain.LotKey{Asset: domain.AssetCCER, Vintage: 2024, ProjectID: "P9", CreditID: "C9"}
	if _, err := r.CreditFromExternal("E1", lot, 10, "BUY-9", ""); !errors.Is(err, domain.ErrUnknownLot) {
		t.Fatalf("未登记批次的CCER划入应拒绝, got %v", err)
	}
	if err := r.RegisterCCERLot("E1", domain.CCERLotInfo{ProjectID: "P9", CreditID: "C9"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.CreditFromExternal("E1", lot, 10, "BUY-9", ""); err != nil {
		t.Fatalf("登记后划入应成功, got %v", err)
	}
	// 幂等: 同划入单重投不重复入账。
	if _, err := r.CreditFromExternal("E1", lot, 10, "BUY-9", ""); err != nil {
		t.Fatal(err)
	}
	if got := mustBalance(t, r, "E1", lot, domain.BucketAvailable); got != 10 {
		t.Fatalf("幂等划入后余额=%d want 10", got)
	}
}
