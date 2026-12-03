package registry

import (
	"carbon-surrender/domain"
)

// FreezeForOrder 交易所挂单: 可用 -> 冻结。
// 截止日前处于冻结桶的配额不计入可清缴资源 —— 引擎快照天然只读取可用桶。
// orderID 作为幂等键: 交易所挂单通知重投不会重复冻结。
func (r *Registry) FreezeForOrder(entityID string, lot domain.LotKey, qty domain.Quantity, orderID string) (domain.LedgerEntry, error) {
	r.mu.RLock()
	unlock, err := r.lockAccounts(entityID)
	r.mu.RUnlock()
	if err != nil {
		return domain.LedgerEntry{}, err
	}
	defer unlock()
	if e, ok := r.findByRef(orderID); ok {
		return e, nil
	}
	e := domain.LedgerEntry{
		Type:         domain.EntryFreeze,
		OccurredAt:   nowFunc(),
		Asset:        lot.Asset,
		Lot:          lot,
		FromEntityID: entityID,
		FromBucket:   domain.BucketAvailable,
		ToEntityID:   entityID,
		ToBucket:     domain.BucketFrozen,
		Quantity:     qty,
		RefID:        orderID,
		Memo:         "交易所挂单冻结",
	}
	if err := r.move(e); err != nil {
		return domain.LedgerEntry{}, err
	}
	return r.appendEntry(e), nil
}

// UnfreezeOrder 撤单/挂单到期: 冻结 -> 可用。
func (r *Registry) UnfreezeOrder(entityID string, lot domain.LotKey, qty domain.Quantity, orderID string) (domain.LedgerEntry, error) {
	r.mu.RLock()
	unlock, err := r.lockAccounts(entityID)
	r.mu.RUnlock()
	if err != nil {
		return domain.LedgerEntry{}, err
	}
	defer unlock()
	refID := orderID + ":UNFREEZE"
	if e, ok := r.findByRef(refID); ok {
		return e, nil
	}
	e := domain.LedgerEntry{
		Type:         domain.EntryUnfreeze,
		OccurredAt:   nowFunc(),
		Asset:        lot.Asset,
		Lot:          lot,
		FromEntityID: entityID,
		FromBucket:   domain.BucketFrozen,
		ToEntityID:   entityID,
		ToBucket:     domain.BucketAvailable,
		Quantity:     qty,
		RefID:        refID,
		Memo:         "撤单/挂单到期解冻",
	}
	if err := r.move(e); err != nil {
		return domain.LedgerEntry{}, err
	}
	return r.appendEntry(e), nil
}

// SettleTrade 挂单成交结算:
// 卖方冻结桶 -> 买方可用桶(同批次资产, 批次属性随资产转移)。
// 买卖双方同时加锁(字典序), 与集团划转共用同一锁顺序, 两类并发消息不会死锁。
func (r *Registry) SettleTrade(sellerID, buyerID string, lot domain.LotKey, qty domain.Quantity, tradeID string) (domain.LedgerEntry, error) {
	r.mu.RLock()
	unlock, err := r.lockAccounts(sellerID, buyerID)
	r.mu.RUnlock()
	if err != nil {
		return domain.LedgerEntry{}, err
	}
	defer unlock()
	if e, ok := r.findByRef(tradeID); ok {
		return e, nil
	}
	e := domain.LedgerEntry{
		Type:         domain.EntryTradeSettle,
		OccurredAt:   nowFunc(),
		Asset:        lot.Asset,
		Lot:          lot,
		FromEntityID: sellerID,
		FromBucket:   domain.BucketFrozen,
		ToEntityID:   buyerID,
		ToBucket:     domain.BucketAvailable,
		Quantity:     qty,
		RefID:        tradeID,
		Memo:         "交易所成交结算",
	}
	if err := r.move(e); err != nil {
		return domain.LedgerEntry{}, err
	}
	ent := r.appendEntry(e)
	// CCER 批次属性随资产转移到买方账户。
	if lot.Asset == domain.AssetCCER {
		r.copyCCERInfo(sellerID, buyerID, lot.CreditID)
	}
	return ent, nil
}

// GroupTransfer 集团内企业间无偿/协议划转(可用桶内资产)。
// 校验: 双方均存在且属于同一集团; 不允许同企业自转; 划出方可用余额充足。
// 与挂单/成交并发时由统一锁顺序保证串行化, 不会出现超划。
func (r *Registry) GroupTransfer(fromID, toID string, lot domain.LotKey, qty domain.Quantity, transferID string) (domain.LedgerEntry, error) {
	if fromID == toID {
		return domain.LedgerEntry{}, domain.ErrSameEntityTransfer
	}
	r.mu.RLock()
	fromAcc, err := r.mustAccount(fromID)
	if err != nil {
		r.mu.RUnlock()
		return domain.LedgerEntry{}, err
	}
	toAcc, err := r.mustAccount(toID)
	if err != nil {
		r.mu.RUnlock()
		return domain.LedgerEntry{}, err
	}
	if fromAcc.GroupID == "" || fromAcc.GroupID != toAcc.GroupID {
		r.mu.RUnlock()
		return domain.LedgerEntry{}, domain.ErrAccountNotFound // 复用: 非集团内对手方拒绝
	}
	unlock, err := r.lockAccounts(fromID, toID)
	r.mu.RUnlock()
	if err != nil {
		return domain.LedgerEntry{}, err
	}
	defer unlock()
	if e, ok := r.findByRef(transferID); ok {
		return e, nil
	}
	e := domain.LedgerEntry{
		Type:         domain.EntryGroupTransfer,
		OccurredAt:   nowFunc(),
		Asset:        lot.Asset,
		Lot:          lot,
		FromEntityID: fromID,
		FromBucket:   domain.BucketAvailable,
		ToEntityID:   toID,
		ToBucket:     domain.BucketAvailable,
		Quantity:     qty,
		RefID:        transferID,
		Memo:         "集团内配额/CCER划转",
	}
	if err := r.move(e); err != nil {
		return domain.LedgerEntry{}, err
	}
	ent := r.appendEntry(e)
	if lot.Asset == domain.AssetCCER {
		r.copyCCERInfo(fromID, toID, lot.CreditID)
	}
	return ent, nil
}

// copyCCERInfo 在账户锁内复制 CCER 批次属性(调用方已持双方账户锁)。
func (r *Registry) copyCCERInfo(fromID, toID, creditID string) {
	from, err := r.mustAccount(fromID)
	if err != nil {
		return
	}
	info, ok := from.ccerLots[creditID]
	if !ok {
		return
	}
	to, err := r.mustAccount(toID)
	if err != nil {
		return
	}
	to.ccerLots[creditID] = info
}
