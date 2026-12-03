package registry

import (
	"carbon-surrender/domain"
)

// MarkCCERPending 发起"全国履约抵销": CCER 可用 -> 待抵销。
//
// 对应附件4第三步: 新 CCER 注登系统冻结相应 CCER, 配额注登系统识别为"待抵销"。
// 待抵销资产:
//   - 不再可交易或用于其他用途(已离开可用桶);
//   - 占用该义务的 5% 抵销上限(引擎 Input.PendingCCER);
//   - 尚未形成有效清缴, 省级审核通过后才由 SurrenderCCER 注销。
//
// requestID 为履约抵销申请单号, 幂等。
func (r *Registry) MarkCCERPending(entityID string, lot domain.LotKey, qty domain.Quantity, complianceYear int, requestID, memo string) (domain.LedgerEntry, error) {
	r.mu.RLock()
	unlock, err := r.lockAccounts(entityID)
	r.mu.RUnlock()
	if err != nil {
		return domain.LedgerEntry{}, err
	}
	defer unlock()
	if e, ok := r.findByRef(requestID); ok {
		return e, nil
	}
	e := domain.LedgerEntry{
		Type:           domain.EntryCCERPending,
		OccurredAt:     nowFunc(),
		Asset:          domain.AssetCCER,
		Lot:            lot,
		FromEntityID:   entityID,
		FromBucket:     domain.BucketAvailable,
		ToEntityID:     entityID,
		ToBucket:       domain.BucketPending,
		Quantity:       qty,
		ComplianceYear: complianceYear,
		RefID:          requestID,
		Memo:           memo,
	}
	if err := r.move(e); err != nil {
		return domain.LedgerEntry{}, err
	}
	return r.appendEntry(e), nil
}

// RecallCCER 待抵销召回: 待抵销 -> 可用。
//
// 两种触发:
//  1. 自动召回: 履约期结束 15 个工作日后仍处于待抵销(省级未审核/清缴未完成);
//  2. 主动撤回: 审核不通过后企业修改申请前的退回。
func (r *Registry) RecallCCER(entityID string, lot domain.LotKey, qty domain.Quantity, complianceYear int, requestID, memo string) (domain.LedgerEntry, error) {
	r.mu.RLock()
	unlock, err := r.lockAccounts(entityID)
	r.mu.RUnlock()
	if err != nil {
		return domain.LedgerEntry{}, err
	}
	defer unlock()
	refID := requestID + ":RECALL"
	if e, ok := r.findByRef(refID); ok {
		return e, nil
	}
	e := domain.LedgerEntry{
		Type:           domain.EntryCCERRecall,
		OccurredAt:     nowFunc(),
		Asset:          domain.AssetCCER,
		Lot:            lot,
		FromEntityID:   entityID,
		FromBucket:     domain.BucketPending,
		ToEntityID:     entityID,
		ToBucket:       domain.BucketAvailable,
		Quantity:       qty,
		ComplianceYear: complianceYear,
		RefID:          refID,
		Memo:           memo,
	}
	if err := r.move(e); err != nil {
		return domain.LedgerEntry{}, err
	}
	return r.appendEntry(e), nil
}

// SurrenderCEA 配额清缴注销: CEA 可用 -> 出系统(清缴桶留痕后注销)。
// obligationID 关联清缴义务, 便于更正重算时定位原清缴资产。
func (r *Registry) SurrenderCEA(entityID string, lot domain.LotKey, qty domain.Quantity, complianceYear int, obligationID, refID string) (domain.LedgerEntry, error) {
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
	e := domain.LedgerEntry{
		Type:           domain.EntrySurrenderCEA,
		OccurredAt:     nowFunc(),
		Asset:          domain.AssetCEA,
		Lot:            lot,
		FromEntityID:   entityID,
		FromBucket:     domain.BucketAvailable,
		ToEntityID:     domain.ExternalGov,
		ToBucket:       domain.BucketSurrender,
		Quantity:       qty,
		ComplianceYear: complianceYear,
		ObligationID:   obligationID,
		RefID:          refID,
		Memo:           "配额清缴注销",
	}
	if err := r.move(e); err != nil {
		return domain.LedgerEntry{}, err
	}
	return r.appendEntry(e), nil
}

// SurrenderCCER 审核通过后的 CCER 抵销注销: 待抵销 -> 出系统。
// 必须来自待抵销桶 —— 不允许绕过"全国履约抵销"申请直接注销。
func (r *Registry) SurrenderCCER(entityID string, lot domain.LotKey, qty domain.Quantity, complianceYear int, obligationID, requestID string) (domain.LedgerEntry, error) {
	r.mu.RLock()
	unlock, err := r.lockAccounts(entityID)
	r.mu.RUnlock()
	if err != nil {
		return domain.LedgerEntry{}, err
	}
	defer unlock()
	refID := requestID + ":SURRENDER"
	if e, ok := r.findByRef(refID); ok {
		return e, nil
	}
	e := domain.LedgerEntry{
		Type:           domain.EntrySurrenderCCER,
		OccurredAt:     nowFunc(),
		Asset:          domain.AssetCCER,
		Lot:            lot,
		FromEntityID:   entityID,
		FromBucket:     domain.BucketPending,
		ToEntityID:     domain.ExternalGov,
		ToBucket:       domain.BucketSurrender,
		Quantity:       qty,
		ComplianceYear: complianceYear,
		ObligationID:   obligationID,
		RefID:          refID,
		Memo:           "CCER抵销注销(省级审核通过)",
	}
	if err := r.move(e); err != nil {
		return domain.LedgerEntry{}, err
	}
	return r.appendEntry(e), nil
}

// ReleaseSurrender 核查更正重算时释放原清缴资产: 出系统 -> 可用。
//
// 仅在义务重算且原清缴量超过新应清缴量时触发(排放量下调)。
// 现实中注登系统按主管部门确认办理配额核减/退回, 这里以反向分录表达,
// 与原清缴分录通过 obligationID 勾稽。
func (r *Registry) ReleaseSurrender(entityID string, original domain.LedgerEntry, releaseQty domain.Quantity, refID string) (domain.LedgerEntry, error) {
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
	e := domain.LedgerEntry{
		Type:           domain.EntrySurrenderRelease,
		OccurredAt:     nowFunc(),
		Asset:          original.Asset,
		Lot:            original.Lot,
		FromEntityID:   domain.ExternalGov,
		FromBucket:     domain.BucketSurrender,
		ToEntityID:     entityID,
		ToBucket:       domain.BucketAvailable,
		Quantity:       releaseQty,
		ComplianceYear: original.ComplianceYear,
		ObligationID:   original.ObligationID,
		RefID:          refID,
		Memo:           "核查更正重算: 退回超额清缴资产",
	}
	if err := r.move(e); err != nil {
		return domain.LedgerEntry{}, err
	}
	return r.appendEntry(e), nil
}

// PendingCCERTotal 汇总某企业某履约年度在待抵销桶的 CCER 总量。
func (r *Registry) PendingCCERTotal(entityID string, complianceYear int) (domain.Quantity, error) {
	snap, err := r.Snapshot(entityID)
	if err != nil {
		return 0, err
	}
	var total domain.Quantity
	for _, b := range snap.Balances {
		if b.Lot.Asset == domain.AssetCCER && b.Bucket == domain.BucketPending {
			total += b.Amount
		}
	}
	return total, nil
}
