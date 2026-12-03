// Package compliance 是配额清缴应用服务层:
// 持有清缴义务(履约通知书的企业内模型)、核查更正记录,
// 编排 registry(资产动作)、engine(纯计算)、policy(规则),
// 对外提供试算、清缴提交、核查更正重算、截止日履约扫描等用例。
package compliance

import (
	"sync"
	"time"

	"carbon-surrender/domain"
)

// ObligationStatus 义务状态机。
type ObligationStatus string

const (
	StatusOpen       ObligationStatus = "OPEN"       // 履约通知书已发, 清缴进行中
	StatusCompleted  ObligationStatus = "COMPLETED"  // 已足额清缴, 注登出具履约完成证明
	StatusOverdue    ObligationStatus = "OVERDUE"    // 截止日未足额, 进入限期整改
	StatusRemediated ObligationStatus = "REMEDIATED" // 整改期内补足
)

// Correction 一次核查数据更正留痕。监督执法调整核查结果后,
// 主管部门 3 个工作日内重算配额调整量 —— 本服务用同一条重算链路响应。
type Correction struct {
	ID            string
	OccurredAt    time.Time
	OldEmissions  domain.Quantity
	NewEmissions  domain.Quantity
	NoticeRef     string // 更正通知文号
	RecalcSummary string // 重算结论摘要
}

// Obligation 某企业某履约年度的清缴义务。
type Obligation struct {
	ID string // 形如 OBL-{entity}-{year}

	EntityID       string
	ComplianceYear int

	// VerifiedEmissions 当前生效的经核查排放量(=应清缴配额量)。
	// 更正直接替换本字段, 历史值在 Corrections 中留痕。
	VerifiedEmissions domain.Quantity

	// ClawbackDebt 核定多退时可用配额不足形成的欠缴, 须先弥补才能完成清缴。
	ClawbackDebt domain.Quantity

	Status      ObligationStatus
	Deadline    time.Time
	OpenedAt    time.Time
	CompletedAt time.Time

	// 已清缴量(按资产类型)。由清缴分录回写, 重算时参与引擎 Input。
	SurrenderedCEA  domain.Quantity
	SurrenderedCCER domain.Quantity

	// PendingCCERRequests 已发起待抵销申请(申请单号 -> 批次/数量),
	// 召回或注销时维护; 引擎据此计算占用 5% 上限的承诺量。
	PendingCCERRequests map[string]PendingRequest

	Corrections []Correction

	mu sync.Mutex
}

// PendingRequest 一笔待抵销 CCER 申请。
type PendingRequest struct {
	RequestID string
	Lot       domain.LotKey
	Quantity  domain.Quantity
	CreatedAt time.Time
}

func (o *Obligation) lock()   { o.mu.Lock() }
func (o *Obligation) unlock() { o.mu.Unlock() }

// SurrenderedTotal 已清缴总量。
func (o *Obligation) SurrenderedTotal() domain.Quantity {
	return o.SurrenderedCEA + o.SurrenderedCCER
}

// EffectivePayable 实际须覆盖的义务量 = 应清缴量 + 欠缴额度。
func (o *Obligation) EffectivePayable() domain.Quantity {
	return o.VerifiedEmissions + o.ClawbackDebt
}
