// Package registry 是集团侧的碳资产登记结算内核(对标注登系统的企业内镜像):
// 维护每家控排企业的 CEA/CCER 账户、不可变复式账本, 以及
// 挂单冻结、集团划转、履约抵销冻结、清缴注销等资产动作。
//
// 并发模型:
//   - 每个账户一把 sync.Mutex, 余额读写只在账户锁内进行;
//   - 跨账户动作(划转/成交)按 AccountID 字典序固定加锁, 杜绝 AB-BA 死锁;
//   - 账本追加用独立的账本锁; 业务动作先锁账户、后追加账本, 锁不跨越外部调用;
//   - RefID 幂等: 同一外部单据重复提交直接返回原分录, 适配交易所/注登系统的消息重投。
package registry

import (
	"sync"

	"carbon-surrender/domain"
)

// account 单个企业的资产账户。CEA 与 CCER 共存于一个账户实体,
// 但按 LotKey + Bucket 分桶记账。
type account struct {
	mu sync.Mutex

	ID       string
	Name     string
	GroupID  string
	IsActive bool

	// balances 桶余额, key = 批次 + 桶。
	balances map[balanceKey]domain.Quantity

	// ccerLots CCER 批次属性(CreditID -> Info), 资格判断与快照使用。
	ccerLots map[string]domain.CCERLotInfo
}

type balanceKey struct {
	lot    domain.LotKey
	bucket domain.Bucket
}

func newAccount(id, name, groupID string) *account {
	return &account{
		ID:       id,
		Name:     name,
		GroupID:  groupID,
		IsActive: true,
		balances: make(map[balanceKey]domain.Quantity),
		ccerLots: make(map[string]domain.CCERLotInfo),
	}
}

// Registry 登记结算器。
type Registry struct {
	mu       sync.RWMutex // 仅保护 accounts map 本身的增删查
	accounts map[string]*account

	ledgerMu sync.Mutex
	ledger   []domain.LedgerEntry
	nextID   int64

	// refIndex 幂等索引: RefID -> 已入账分录ID。空 RefID 不做幂等控制。
	refIndex map[string]int64
}

// New 创建空登记结算器。
func New() *Registry {
	return &Registry{
		accounts: make(map[string]*account),
		refIndex: make(map[string]int64),
	}
}

// OpenAccount 开户。
func (r *Registry) OpenAccount(id, name, groupID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.accounts[id]; ok {
		return domain.ErrAccountExists
	}
	r.accounts[id] = newAccount(id, name, groupID)
	return nil
}

func (r *Registry) mustAccount(id string) (*account, error) {
	a, ok := r.accounts[id]
	if !ok {
		return nil, domain.ErrAccountNotFound
	}
	return a, nil
}

// GroupID 返回企业所属集团(校验集团内划转资格用)。
func (r *Registry) GroupID(entityID string) (string, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	a, err := r.mustAccount(entityID)
	if err != nil {
		return "", err
	}
	return a.GroupID, nil
}
