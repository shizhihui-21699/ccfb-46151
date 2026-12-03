// Package policy 集中表达全国碳市场清缴规则。
//
// 规则依据(截至 2026-12 现行有效口径):
//
//  1. 国环规气候〔2024〕1 号《关于做好2023、2024年度发电行业全国碳排放权
//     交易配额分配及清缴相关工作的通知》:
//     - CCER 抵销比例不得超过应清缴配额量的 5%;
//     - 2024-01-22 全国温室气体自愿减排交易市场启动后登记的 CCER 可用于
//     抵销 2023、2024 年度清缴;
//     - 2017-03-14 前备案的旧 CCER 仅可在 2024-12-31 前抵销 2023 年度;
//     - 预分配 + 核定两批到账; 监督执法调整核查结果的, 3 个工作日内重算配额调整量。
//  2. 生态环境部《温室气体自愿减排项目设计与实施指南》:
//     减排量"计入期开始时间应当在 2020 年 9 月 22 日之后"。
//  3. 附件 4《重点排放单位使用 CCER 抵销配额清缴程序》:
//     CCER 发起全国履约抵销后进入"待抵销"冻结; 履约期结束 15 个工作日后
//     仍处于待抵销状态的自动召回一般持有账户。
//  4. 配额结转: 上年及更早年度配额可结转后续年度使用; 不允许借用未来年度配额。
//
// 规则按年度配置 —— 每个履约周期生态环境部都会发文更新细节,
// 服务不应把年份/日期/比例硬编码在流程代码里。
package policy

import (
	"time"

	"carbon-surrender/domain"
)

// BasisPoint 万分比。5% = 500bp, 用整数比例避免浮点误差。
type BasisPoint int

// YearPolicy 单个履约年度的规则。
type YearPolicy struct {
	Year int

	// SurrenderDeadline 履约截止日(当日 24:00 前须完成清缴)。
	// 2023 年度为 2024-12-31, 2024 年度为 2025-12-31。
	SurrenderDeadline time.Time

	// CCERCapBp CCER 抵销上限, 基数为"应清缴配额量"(=经核查排放量)。现行 500bp(5%)。
	CCERCapBp BasisPoint

	// MinCreditPeriodOn 可抵销 CCER 的计入期开始时间下界(不含当日之后, 即严格大于)。
	// 现行规则: 2020-09-22 之后。
	MinCreditPeriodOn time.Time

	// NewCCERMarketStart 新 CCER 市场启动日。该日及之后登记(签发)的新 CCER 可抵销。
	NewCCERMarketStart time.Time

	// AllowLegacyCCER 是否允许旧 CCER(2017-03-14 前备案)抵销本年度。
	AllowLegacyCCER bool
	// LegacyCCERUseDeadline 旧 CCER 可用于本年度抵销的最后期限。
	LegacyCCERUseDeadline time.Time

	// AllowedMethodologies 允许的方法学白名单(空表示不限制)。
	// 新市场首批: 造林碳汇(再造林)、并网海上风电、并网光热发电、红树林营造。
	AllowedMethodologies map[string]bool

	// DisallowSelfProjectCCER 重点排放单位能否用自有项目 CCER 抵销自身义务。
	// 延续首个履约周期抵销程序的限制口径, 默认 true(不允许), 留配置开关。
	DisallowSelfProjectCCER bool

	// PendingRecallWorkdays 履约期结束后多少个工作日自动召回待抵销 CCER。现行 15。
	PendingRecallWorkdays int
}

// CCERCap 按应清缴配额量计算 CCER 抵销硬上限(吨), 整数向下取整。
// 例: 应清缴 1_000_030 吨, 5% -> 50_001 吨(1_000_030*500/10000)。
func (p YearPolicy) CCERCap(payable domain.Quantity) domain.Quantity {
	if payable <= 0 {
		return 0
	}
	return domain.Quantity(int64(payable) * int64(p.CCERCapBp) / 10000)
}

// IsCCEREligible 判断某 CCER 批次在 now 时点能否用于该年度义务的抵销。
// 任一条件不满足即返回 false 和原因(原因仅用于日志/拒绝提示, 不参与控制流)。
func (p YearPolicy) IsCCEREligible(lot domain.CCERLotInfo, entityID string, now time.Time) (bool, string) {
	if lot.Legacy {
		if !p.AllowLegacyCCER {
			return false, "旧CCER不得抵销该年度"
		}
		if now.After(p.LegacyCCERUseDeadline) {
			return false, "旧CCER抵销受理期限已过"
		}
		return true, ""
	}

	// 新 CCER: 市场启动后登记(签发)。
	if lot.IssuedAt.Before(p.NewCCERMarketStart) {
		return false, "CCER签发于新市场启动之前"
	}
	// 官方指南口径: 计入期开始时间应当在 2020-09-22 之后。
	if !lot.CreditPeriodOn.After(p.MinCreditPeriodOn) {
		return false, "计入期开始时间不晚于2020-09-22"
	}
	if len(p.AllowedMethodologies) > 0 && !p.AllowedMethodologies[lot.Methodology] {
		return false, "方法学不在本年度抵销白名单"
	}
	if p.DisallowSelfProjectCCER && lot.ProjectOwnerID == entityID {
		return false, "不得使用自有项目产生的CCER抵销自身清缴义务"
	}
	return true, ""
}

// IsCEAVintageUsable 配额年度标签能否用于 targetYear 的清缴。
// 规则: vintage <= targetYear 可用(当年 + 历年结转); vintage > targetYear 即借用未来配额, 禁止。
func IsCEAVintageUsable(vintage, targetYear int) bool {
	return vintage <= targetYear
}

// Registry 按年度返回规则, 未配置年度返回 false。
type Registry struct {
	byYear map[int]YearPolicy
}

func NewRegistry(policies ...YearPolicy) *Registry {
	r := &Registry{byYear: make(map[int]YearPolicy, len(policies))}
	for _, p := range policies {
		r.byYear[p.Year] = p
	}
	return r
}

func (r *Registry) Get(year int) (YearPolicy, bool) {
	p, ok := r.byYear[year]
	return p, ok
}

// Default2023Policy 2023 履约年度规则(国环规气候〔2024〕1号口径)。
func Default2023Policy() YearPolicy {
	return YearPolicy{
		Year:                    2023,
		SurrenderDeadline:       time.Date(2024, 12, 31, 23, 59, 59, 0, time.Local),
		CCERCapBp:               500,
		MinCreditPeriodOn:       time.Date(2020, 9, 22, 0, 0, 0, 0, time.Local),
		NewCCERMarketStart:      time.Date(2024, 1, 22, 0, 0, 0, 0, time.Local),
		AllowLegacyCCER:         true,
		LegacyCCERUseDeadline:   time.Date(2024, 12, 31, 23, 59, 59, 0, time.Local),
		AllowedMethodologies:    defaultMethodologies(),
		DisallowSelfProjectCCER: true,
		PendingRecallWorkdays:   15,
	}
}

// Default2024Policy 2024 履约年度规则(同文; 旧 CCER 不可用于 2024 年度)。
func Default2024Policy() YearPolicy {
	return YearPolicy{
		Year:                    2024,
		SurrenderDeadline:       time.Date(2025, 12, 31, 23, 59, 59, 0, time.Local),
		CCERCapBp:               500,
		MinCreditPeriodOn:       time.Date(2020, 9, 22, 0, 0, 0, 0, time.Local),
		NewCCERMarketStart:      time.Date(2024, 1, 22, 0, 0, 0, 0, time.Local),
		AllowLegacyCCER:         false,
		AllowedMethodologies:    defaultMethodologies(),
		DisallowSelfProjectCCER: true,
		PendingRecallWorkdays:   15,
	}
}

func defaultMethodologies() map[string]bool {
	return map[string]bool{
		"造林碳汇":   true, // CCER-14-001-V01 再造林(规范名以注登系统登记为准)
		"并网海上风电": true, // CCER-002-V01
		"并网光热发电": true, // CCER-001-V01
		"红树林营造":  true, // CCER-14-002-V01
	}
}
