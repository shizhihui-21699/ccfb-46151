package registry

import (
	"carbon-surrender/domain"
)

// RegisterCCERLot 登记 CCER 批次的资格属性。
// 批次属性来自全国温室气体自愿减排注册登记系统的项目/减排量登记信息,
// 入账前必须先登记, 否则该批次无法通过资格校验、不能用于抵销。
func (r *Registry) RegisterCCERLot(entityID string, info domain.CCERLotInfo) error {
	return r.registerCCERLot(entityID, info)
}

// CreditFromExternal 外部系统买入划入: 系统边界外 -> 企业可用桶。
//
// 典型场景: 企业在 CCER 交易系统买入后, 减排量从交易系统划转到
// 自愿减排注登系统一般持有账户。refID 取注登划入单号, 幂等防重。
// 调用前须已 RegisterCCERLot 登记同 CreditID 的批次属性。
func (r *Registry) CreditFromExternal(entityID string, lot domain.LotKey, qty domain.Quantity, refID, memo string) (domain.LedgerEntry, error) {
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
	if lot.Asset == domain.AssetCCER {
		a, err := r.mustAccount(entityID)
		if err != nil {
			return domain.LedgerEntry{}, err
		}
		if _, known := a.ccerLots[lot.CreditID]; !known {
			return domain.LedgerEntry{}, domain.ErrUnknownLot
		}
	}
	e := domain.LedgerEntry{
		Type:         domain.EntryExternalCredit,
		OccurredAt:   nowFunc(),
		Asset:        lot.Asset,
		Lot:          lot,
		FromEntityID: domain.ExternalGov,
		ToEntityID:   entityID,
		ToBucket:     domain.BucketAvailable,
		Quantity:     qty,
		RefID:        refID,
		Memo:         memo,
	}
	if err := r.move(e); err != nil {
		return domain.LedgerEntry{}, err
	}
	return r.appendEntry(e), nil
}
