package registry

import (
	"sort"

	"carbon-surrender/domain"
)

// PreAllocate 预分配配额到账(第一批)。
// 对应注登系统按省级主管部门数据表发放的年度配额标的, 进入企业可用桶。
// refID 取主管部门数据表/注登发放单号, 保证消息重投不重复入账。
func (r *Registry) PreAllocate(entityID string, vintage int, qty domain.Quantity, refID, memo string) (domain.LedgerEntry, error) {
	r.mu.RLock()
	unlock, err := r.lockAccounts(entityID)
	r.mu.RUnlock()
	if err != nil {
		return domain.LedgerEntry{}, err
	}
	defer unlock()

	if e, ok := r.findByRef(refID); ok {
		return e, nil
	}
	lot := domain.LotKey{Asset: domain.AssetCEA, Vintage: vintage}
	e := domain.LedgerEntry{
		Type:           domain.EntryPreAllocation,
		OccurredAt:     nowFunc(),
		Asset:          domain.AssetCEA,
		Lot:            lot,
		FromEntityID:   domain.ExternalGov,
		FromBucket:     "",
		ToEntityID:     entityID,
		ToBucket:       domain.BucketAvailable,
		Quantity:       qty,
		ComplianceYear: vintage,
		RefID:          refID,
		Memo:           memo,
	}
	if err := r.move(e); err != nil {
		return domain.LedgerEntry{}, err
	}
	return r.appendEntry(e), nil
}

// FinalAdjust 核定配额发放(第二批) —— "多退少补"的统一入口。
//
// delta > 0: 少补, 主管部门补发配额, 入可用桶;
// delta < 0: 多退, 需扣回 |delta|。扣回先消耗可用桶(各年度可用配额按 vintage
//
//	升序扣减, 先扣当年再动结转); 可用不足时, 能扣多少扣多少,
//	剩余部分形成 ClawbackDebt 欠缴额度 —— 该企业在弥补前无法完成清缴。
//
// 返回实际扣回量与欠缴量(补发场景两者均为 0)。
func (r *Registry) FinalAdjust(entityID string, year int, delta domain.Quantity, refID, memo string) (AdjustResult, error) {
	r.mu.RLock()
	unlock, err := r.lockAccounts(entityID)
	r.mu.RUnlock()
	if err != nil {
		return AdjustResult{}, err
	}
	defer unlock()

	if e, ok := r.findByRef(refID); ok {
		// 幂等重放: 结果从分录反推不出欠缴, 直接返回分录本身, 调用方按 RefID 去重即可。
		return AdjustResult{Entry: e}, nil
	}

	lot := domain.LotKey{Asset: domain.AssetCEA, Vintage: year}
	if delta >= 0 {
		e := domain.LedgerEntry{
			Type:           domain.EntryFinalAdjustment,
			OccurredAt:     nowFunc(),
			Asset:          domain.AssetCEA,
			Lot:            lot,
			FromEntityID:   domain.ExternalGov,
			ToEntityID:     entityID,
			ToBucket:       domain.BucketAvailable,
			Quantity:       delta,
			ComplianceYear: year,
			RefID:          refID,
			Memo:           memo,
		}
		if err := r.move(e); err != nil {
			return AdjustResult{}, err
		}
		return AdjustResult{Entry: r.appendEntry(e)}, nil
	}

	needClawback := -delta
	a, err := r.mustAccount(entityID)
	if err != nil {
		return AdjustResult{}, err
	}
	// 收集可用 CEA 桶, vintage 升序(先当年后历年结转; 冻结桶不参与扣回,
	// 与"挂单冻结资产不被内部动作挪用"的口径一致)。
	type avail struct {
		key balanceKey
		qty domain.Quantity
	}
	pools := make([]avail, 0)
	for k, v := range a.balances {
		if k.lot.Asset == domain.AssetCEA && k.bucket == domain.BucketAvailable && v > 0 {
			pools = append(pools, avail{k, v})
		}
	}
	sort.Slice(pools, func(i, j int) bool {
		return pools[i].key.lot.Vintage < pools[j].key.lot.Vintage
	})

	remaining := needClawback
	for _, p := range pools {
		if remaining <= 0 {
			break
		}
		take := minQty(p.qty, remaining)
		e := domain.LedgerEntry{
			Type:           domain.EntryClawback,
			OccurredAt:     nowFunc(),
			Asset:          domain.AssetCEA,
			Lot:            p.key.lot,
			FromEntityID:   entityID,
			FromBucket:     domain.BucketAvailable,
			ToEntityID:     domain.ExternalGov,
			ToBucket:       "",
			Quantity:       take,
			ComplianceYear: year,
			RefID:          refID,
			Memo:           memo,
		}
		if err := r.move(e); err != nil {
			return AdjustResult{}, err
		}
		r.appendEntry(e)
		remaining -= take
	}

	res := AdjustResult{
		ClawedBack: needClawback - remaining,
		Debt:       remaining,
	}
	if remaining > 0 {
		// 欠缴额度不产生资产分录(没有资产可动), 在义务侧由 ClawbackDebt 体现;
		// 此处留一条更正类备忘录分录, 保证核定调整单据在账本上可追溯。
		e := domain.LedgerEntry{
			Type:           domain.EntryClawback,
			OccurredAt:     nowFunc(),
			Asset:          domain.AssetCEA,
			Lot:            lot,
			FromEntityID:   "",
			ToEntityID:     "",
			Quantity:       remaining,
			ComplianceYear: year,
			RefID:          refID + ":DEBT",
			Memo:           memo + "; 可用配额不足, 形成欠缴",
		}
		res.DebtEntry = r.appendEntry(e)
	}
	return res, nil
}

// AdjustResult 核定调整结果。
type AdjustResult struct {
	Entry      domain.LedgerEntry // 补发或首条扣回分录
	ClawedBack domain.Quantity    // 实际扣回量
	Debt       domain.Quantity    // 可用不足形成的欠缴量
	DebtEntry  domain.LedgerEntry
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
