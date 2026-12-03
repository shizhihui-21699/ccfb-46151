package registry

import (
	"sort"
	"time"

	"carbon-surrender/domain"
)

// lockAccounts 按账户 ID 字典序固定顺序加锁, 返回逆序解锁函数。
// 所有跨账户动作必须经此入口, 保证全局一致的锁顺序, 杜绝 AB-BA 死锁。
// 调用方须已持有 r.mu.RLock() 或保证账户在操作期间不会被删除。
func (r *Registry) lockAccounts(ids ...string) (func(), error) {
	uniq := uniqueSorted(ids)
	accs := make([]*account, 0, len(uniq))
	for _, id := range uniq {
		a, err := r.mustAccount(id)
		if err != nil {
			return nil, err
		}
		accs = append(accs, a)
	}
	for _, a := range accs {
		a.mu.Lock()
	}
	return func() {
		for i := len(accs) - 1; i >= 0; i-- {
			accs[i].mu.Unlock()
		}
	}, nil
}

func uniqueSorted(ids []string) []string {
	seen := make(map[string]struct{}, len(ids))
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// move 在已加锁前提下做一次桶内余额搬运, 并做余额非负校验。
// 系统边界外对手方(GOV/EXCHANGE/空)没有企业账户, 对应方向只做单边记账:
// 边界 -> 企业 为入账, 企业 -> 边界 为注销。
func (r *Registry) move(e domain.LedgerEntry) error {
	if e.Quantity <= 0 {
		return domain.ErrInvalidQuantity
	}
	if !domain.IsExternalCounterparty(e.FromEntityID) {
		from, err := r.mustAccount(e.FromEntityID)
		if err != nil {
			return err
		}
		k := balanceKey{lot: e.Lot, bucket: e.FromBucket}
		if from.balances[k] < e.Quantity {
			return domain.ErrInsufficientBalance
		}
		from.balances[k] -= e.Quantity
	}
	if !domain.IsExternalCounterparty(e.ToEntityID) {
		to, err := r.mustAccount(e.ToEntityID)
		if err != nil {
			return err
		}
		k := balanceKey{lot: e.Lot, bucket: e.ToBucket}
		to.balances[k] += e.Quantity
	}
	return nil
}

// appendEntry 追加分录并登记幂等键。须在相关账户锁持有期间调用,
// 使"余额变动 + 账本留痕"对同一把锁上的观察者呈现为原子动作。
func (r *Registry) appendEntry(e domain.LedgerEntry) domain.LedgerEntry {
	r.ledgerMu.Lock()
	defer r.ledgerMu.Unlock()
	r.nextID++
	e.ID = r.nextID
	r.ledger = append(r.ledger, e)
	if e.RefID != "" {
		r.refIndex[e.RefID] = e.ID
	}
	return e
}

// findByRef 在幂等索引中查单。账本锁内读取。
func (r *Registry) findByRef(refID string) (domain.LedgerEntry, bool) {
	r.ledgerMu.Lock()
	defer r.ledgerMu.Unlock()
	id, ok := r.refIndex[refID]
	if !ok {
		return domain.LedgerEntry{}, false
	}
	return r.ledger[id-1], true
}

// Ledger 返回账本只读副本(按入账顺序)。
func (r *Registry) Ledger() []domain.LedgerEntry {
	r.ledgerMu.Lock()
	defer r.ledgerMu.Unlock()
	out := make([]domain.LedgerEntry, len(r.ledger))
	copy(out, r.ledger)
	return out
}

// registerCCERLot 登记 CCER 批次属性。
func (r *Registry) registerCCERLot(entityID string, info domain.CCERLotInfo) error {
	r.mu.RLock()
	a, err := r.mustAccount(entityID)
	r.mu.RUnlock()
	if err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.ccerLots[info.CreditID] = info
	return nil
}

// Balances 返回某企业全部桶余额的只读副本。
func (r *Registry) Balances(entityID string) ([]domain.Balance, error) {
	r.mu.RLock()
	a, err := r.mustAccount(entityID)
	r.mu.RUnlock()
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]domain.Balance, 0, len(a.balances))
	for k, v := range a.balances {
		if v == 0 {
			continue
		}
		out = append(out, domain.Balance{
			EntityID: entityID, Lot: k.lot, Bucket: k.bucket, Amount: v,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Lot.Asset != out[j].Lot.Asset {
			return out[i].Lot.Asset < out[j].Lot.Asset
		}
		if out[i].Bucket != out[j].Bucket {
			return out[i].Bucket < out[j].Bucket
		}
		return out[i].Lot.CreditID < out[j].Lot.CreditID
	})
	return out, nil
}

// Snapshot 生成纯计算引擎所需的持仓快照。
func (r *Registry) Snapshot(entityID string) (domain.Snapshot, error) {
	r.mu.RLock()
	a, err := r.mustAccount(entityID)
	r.mu.RUnlock()
	if err != nil {
		return domain.Snapshot{}, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()

	snap := domain.Snapshot{
		EntityID:    entityID,
		CCERInfo:    make(map[string]domain.CCERLotInfo, len(a.ccerLots)),
		CCERPending: make(map[string]domain.Quantity),
	}
	for k, v := range a.balances {
		if v == 0 {
			continue
		}
		snap.Asset = k.lot.Asset // 末值无妨, 调用方按行过滤
		snap.Balances = append(snap.Balances, domain.Balance{
			EntityID: entityID, Lot: k.lot, Bucket: k.bucket, Amount: v,
		})
		if k.lot.Asset == domain.AssetCCER && k.bucket == domain.BucketPending {
			snap.CCERPending[k.lot.CreditID] += v
		}
	}
	for id, info := range a.ccerLots {
		snap.CCERInfo[id] = info
	}
	return snap, nil
}

// Rebuild 从账本重放重建全部余额, 与当前余额比对。
// 这是"账本为唯一事实来源"的自检手段: 测试与夜间核对任务调用,
// 任何不一致都说明记账路径绕过了账本。
func (r *Registry) Rebuild() (map[string]map[balanceKey]domain.Quantity, error) {
	r.ledgerMu.Lock()
	entries := make([]domain.LedgerEntry, len(r.ledger))
	copy(entries, r.ledger)
	r.ledgerMu.Unlock()

	got := make(map[string]map[balanceKey]domain.Quantity)
	add := func(entity string, k balanceKey, delta domain.Quantity) {
		m := got[entity]
		if m == nil {
			m = make(map[balanceKey]domain.Quantity)
			got[entity] = m
		}
		m[k] += delta
		if m[k] < 0 {
			panic(domain.ErrNegativeAfterApply) // 账本本身不合法
		}
	}
	for _, e := range entries {
		k := balanceKey{lot: e.Lot, bucket: e.FromBucket}
		if !domain.IsExternalCounterparty(e.FromEntityID) {
			add(e.FromEntityID, k, -e.Quantity)
		}
		k = balanceKey{lot: e.Lot, bucket: e.ToBucket}
		if !domain.IsExternalCounterparty(e.ToEntityID) {
			add(e.ToEntityID, k, e.Quantity)
		}
	}
	return got, nil
}

// VerifyInvariant 比对重放结果与在线余额, 不一致返回错误。
func (r *Registry) VerifyInvariant() error {
	got, err := r.Rebuild()
	if err != nil {
		return err
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	for id, a := range r.accounts {
		a.mu.Lock()
		want := got[id] // 重放结果中该账户的全量桶余额(含零值键)
		// 在线余额中的每个非零桶都必须与重放值相等。
		for k, v := range a.balances {
			if v == 0 {
				continue
			}
			if want[k] != v {
				a.mu.Unlock()
				return domain.ErrNegativeAfterApply
			}
		}
		// 重放中存在、但在线余额缺失或不等的桶。
		for k, v := range want {
			if v == 0 {
				continue
			}
			if a.balances[k] != v {
				a.mu.Unlock()
				return domain.ErrNegativeAfterApply
			}
		}
		a.mu.Unlock()
	}
	return nil
}

// nowFunc 可注入时钟; 默认墙钟。测试可替换。
var nowFunc = time.Now

// SetClock 替换时钟(仅测试使用)。
func SetClock(f func() time.Time) func() {
	old := nowFunc
	nowFunc = f
	return func() { nowFunc = old }
}
