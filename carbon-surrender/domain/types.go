// Package domain 定义配额清缴领域的共享内核:
// 资产、批次(Lot)、桶(可用/冻结/待抵销/已清缴)、分录与账本标识。
//
// 全国碳市场两套登记系统对应两类资产:
//   - CEA: 全国碳排放权配额(碳排放权注册登记系统, "中碳登"), 按年度标的管理;
//   - CCER: 核证自愿减排量(全国温室气体自愿减排注册登记系统), 按项目/批次管理。
package domain

import (
	"errors"
	"time"
)

// Quantity 所有资产数量统一用 int64 整数(吨二氧化碳当量)。
// 配额与 CCER 的最小单位均为 1 吨, 禁止使用 float 做资金/资产账。
type Quantity int64

// AssetType 资产类型。
type AssetType string

const (
	AssetCEA  AssetType = "CEA"  // 全国碳排放配额
	AssetCCER AssetType = "CCER" // 核证自愿减排量
)

// Bucket 资产在账户内的状态桶。同一批资产在任意时刻只能处于一个桶,
// 桶之间的流转必须由 LedgerEntry 记录, 不允许直接改余额。
type Bucket string

const (
	BucketAvailable Bucket = "AVAILABLE" // 一般持有账户: 可用
	BucketFrozen    Bucket = "FROZEN"    // 交易所冻结挂单: 截止日前不计入可清缴资源
	BucketPending   Bucket = "PENDING"   // CCER "待抵销": 已发起全国履约抵销, 等待省级审核
	BucketSurrender Bucket = "SURRENDER" // 已清缴/已注销: 退出流通
)

// 系统边界外的对手方标识。政府发放/清缴注销、交易所冻结等跨边界动作以此为账对方。
const (
	ExternalGov      = "GOV"      // 生态环境主管部门/注登机构
	ExternalExchange = "EXCHANGE" // 交易机构(全国碳市场交易系统)
)

// IsExternalCounterparty 判断实体标识是否为系统边界外对手方。
// 边界对手方在企业内镜像账本中没有账户, 入账/注销时跳过账户余额查找。
// 空字符串同样视为边界(如纯出系统的注销分录 FromBucket 为空的情形)。
func IsExternalCounterparty(entityID string) bool {
	switch entityID {
	case "", ExternalGov, ExternalExchange:
		return true
	default:
		return false
	}
}

// LotKey 定位一批可追溯的资产。
//
// CEA 以 Vintage(配额年度) 区分标的 —— 全国碳市场每年创建独立年度配额标的,
// 结转后年度属性不变; 同一企业同一年度的配额在余额层面合并, 明细由账本保留。
// CCER 以 ProjectID + CreditID(减排量批次/签发编号) 区分,
// 因为抵销资格取决于项目开工/计入期日期、方法学、是否自有项目等批次属性。
type LotKey struct {
	Asset     AssetType
	Vintage   int    // CEA: 配额年度; CCER: 签发年度(仅用于展示/过滤)
	ProjectID string // CCER: 项目编号; CEA 为空
	CreditID  string // CCER: 减排量批次编号; CEA 为空
}

// CCERLotInfo CCER 批次的资格属性。资格判断在 policy 包, 属性随批次登记。
type CCERLotInfo struct {
	ProjectID      string
	CreditID       string
	Methodology    string    // 方法学编号/名称
	ProjectOwnerID string    // 项目业主企业ID(自有项目 CCER 抵销限制用)
	StartDate      time.Time // 项目开工日期
	CreditPeriodOn time.Time // 计入期开始时间(官方规则约束的是这个日期, 须晚于 2020-09-22)
	IssuedAt       time.Time // 减排量登记(签发)时间
	// Legacy 为 true 表示 2017-03-14 前已备案的旧 CCER。
	// 旧 CCER 仅可在规定期限内抵销指定年度(2024-12-31 前抵销 2023 年度)。
	Legacy bool
}

// EntryType 账本分录类型, 覆盖全部业务动作。
type EntryType string

const (
	EntryPreAllocation    EntryType = "PRE_ALLOCATION"          // 预分配配额到账
	EntryFinalAdjustment  EntryType = "FINAL_ADJUSTMENT"        // 核定后多退少补(可正可负)
	EntryClawback         EntryType = "CLAWBACK"                // 核定扣回(少补方向, 可用不足时形成欠缴)
	EntryFreeze           EntryType = "FREEZE_ORDER"            // 交易所挂单冻结
	EntryUnfreeze         EntryType = "UNFREEZE_ORDER"          // 撤单/未成交解冻
	EntryTradeSettle      EntryType = "TRADE_SETTLE"            // 成交结算(冻结桶转出)
	EntryExternalCredit   EntryType = "EXTERNAL_CREDIT"         // 外部系统买入划入(交易所购CCER入注登账户)
	EntryGroupTransfer    EntryType = "GROUP_TRANSFER"          // 集团内划转
	EntryCCERPending      EntryType = "CCER_PENDING"            // CCER 发起履约抵销 -> 待抵销
	EntryCCERRecall       EntryType = "CCER_RECALL"             // 待抵销召回(履约期结束 15 个工作日等)
	EntrySurrenderCEA     EntryType = "SURRENDER_CEA"           // 配额清缴注销
	EntrySurrenderCCER    EntryType = "SURRENDER_CCER"          // CCER 抵销注销
	EntrySurrenderRelease EntryType = "SURRENDER_RELEASE"       // 更正重算: 释放原清缴资产
	EntryCorrection       EntryType = "VERIFICATION_CORRECTION" // 核查数据更正(义务侧留痕)
)

// LedgerEntry 不可变复式分录。每条分录描述一批资产从一个桶到另一个桶
// (或跨账户/跨系统边界)的一次移动, 账本只追加、不修改、不删除。
type LedgerEntry struct {
	ID         int64
	Type       EntryType
	OccurredAt time.Time
	// 资产定位
	Asset AssetType
	Lot   LotKey
	// 账: 从谁的哪个桶出, 入谁的哪个桶。
	FromEntityID string
	FromBucket   Bucket
	ToEntityID   string
	ToBucket     Bucket
	Quantity     Quantity
	// 业务关联
	ComplianceYear int    // 履约年度(清缴/分配相关动作必填)
	ObligationID   string // 关联清缴义务(可选)
	RefID          string // 外部单据/幂等键(挂单ID、划转单号、更正通知文号等)
	Memo           string
}

// Balance 某企业某批资产在某个桶内的余额。
type Balance struct {
	EntityID string
	Lot      LotKey
	Bucket   Bucket
	Amount   Quantity
}

// Snapshot 某企业某类资产按批次/桶汇总后的持仓视图, 供纯计算引擎使用。
type Snapshot struct {
	EntityID    string
	Asset       AssetType
	Balances    []Balance
	CCERInfo    map[string]CCERLotInfo // key = CreditID
	CCERPending map[string]Quantity    // 已处于待抵销桶的 CCER(按 CreditID)
}

// 领域错误。服务层对预期内的规则拒绝返回这些哨兵错误, 便于调用方区分。
var (
	ErrAccountNotFound     = errors.New("domain: 账户不存在")
	ErrAccountExists       = errors.New("domain: 账户已存在")
	ErrInsufficientBalance = errors.New("domain: 可用/冻结余额不足")
	ErrLotNotEligible      = errors.New("domain: 该批次资产不具备本业务资格")
	ErrUnknownLot          = errors.New("domain: 未知资产批次")
	ErrInvalidQuantity     = errors.New("domain: 数量必须为正")
	ErrObligationNotFound  = errors.New("domain: 清缴义务不存在")
	ErrObligationFinalized = errors.New("domain: 清缴义务已截止办结")
	ErrDuplicateRef        = errors.New("domain: 相同业务单据重复提交")
	ErrSameEntityTransfer  = errors.New("domain: 划转双方不能为同一企业")
	ErrCCERCapExceeded     = errors.New("domain: CCER 抵销比例超过上限")
	ErrDeadlinePassed      = errors.New("domain: 已超过履约截止时间")
	ErrNegativeAfterApply  = errors.New("domain: 分录应用后出现负余额(账本不变量被破坏)")
)
