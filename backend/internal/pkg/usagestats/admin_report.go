package usagestats

import (
	"encoding/json"
	"fmt"
	"sort"

	"github.com/shopspring/decimal"
)

// AdminReportRow is one additive row of an overview slice. Only the endpoint
// pairs contribute to the headline totals. Model pairs preserve both sources so
// changing the display dimension never changes the filtered cohort.
type AdminReportRow struct {
	Kind    string `json:"kind"`
	Label   string `json:"label,omitempty"`
	Other   string `json:"other,omitempty"`
	GroupID int64  `json:"group_id,omitempty"`
	AdminReportMeasures
}

type AdminReportMeasures struct {
	Requests      int64           `json:"requests"`
	Input         int64           `json:"input,omitempty"`
	Output        int64           `json:"output,omitempty"`
	Creation      int64           `json:"creation,omitempty"`
	Read          int64           `json:"read,omitempty"`
	ModelTotal    int64           `json:"model_total,omitempty"`
	DurationSum   int64           `json:"duration_sum,omitempty"`
	DurationCount int64           `json:"duration_count,omitempty"`
	Cost          decimal.Decimal `json:"cost"`
	ActualCost    decimal.Decimal `json:"actual_cost"`
	AccountCost   decimal.Decimal `json:"account_cost"`
}

func (v *AdminReportMeasures) add(a AdminReportMeasures) {
	v.Requests += a.Requests
	v.Input += a.Input
	v.Output += a.Output
	v.Creation += a.Creation
	v.Read += a.Read
	v.ModelTotal += a.ModelTotal
	v.DurationSum += a.DurationSum
	v.DurationCount += a.DurationCount
	v.Cost = v.Cost.Add(a.Cost)
	v.ActualCost = v.ActualCost.Add(a.ActualCost)
	v.AccountCost = v.AccountCost.Add(a.AccountCost)
}

func (v AdminReportMeasures) tokens() int64 { return v.Input + v.Output + v.Creation + v.Read }

type AdminReportResult struct {
	Stats  AdminReportStats       `json:"stats"`
	Trend  []TrendDataPoint       `json:"trend"`
	Groups []GroupStat            `json:"groups"`
	Models map[string][]ModelStat `json:"models"`
}

// A completed report always contains all three endpoint series. The shared
// synchronous API omits empty series; here [] distinguishes a measured zero
// from an interrupted or incomplete response.
type AdminReportStats UsageStats

func (s AdminReportStats) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		UsageStats
		Endpoints         []EndpointStat `json:"endpoints"`
		UpstreamEndpoints []EndpointStat `json:"upstream_endpoints"`
		EndpointPaths     []EndpointStat `json:"endpoint_paths"`
	}{UsageStats(s), s.Endpoints, s.UpstreamEndpoints, s.EndpointPaths})
}

type reportDimension[K comparable] map[K]AdminReportMeasures

func (d reportDimension[K]) add(k K, v AdminReportMeasures) {
	current := d[k]
	current.add(v)
	d[k] = current
}

type AdminReportAccumulator struct {
	total      AdminReportMeasures
	trend      reportDimension[string]
	groups     reportDimension[int64]
	groupNames map[int64]string
	models     map[string]reportDimension[string]
	inbound    reportDimension[string]
	upstream   reportDimension[string]
	paths      reportDimension[string]
}

func NewAdminReportAccumulator() *AdminReportAccumulator {
	return &AdminReportAccumulator{
		trend: make(reportDimension[string]), groups: make(reportDimension[int64]), groupNames: make(map[int64]string),
		models:  map[string]reportDimension[string]{ModelSourceRequested: {}, ModelSourceUpstream: {}, ModelSourceMapping: {}},
		inbound: make(reportDimension[string]), upstream: make(reportDimension[string]), paths: make(reportDimension[string]),
	}
}

func (a *AdminReportAccumulator) Add(rows []AdminReportRow) error {
	for _, row := range rows {
		v := row.AdminReportMeasures
		switch row.Kind {
		case "endpoints":
			a.total.add(v)
			a.inbound.add(row.Label, v)
			a.upstream.add(row.Other, v)
			a.paths.add(row.Label+" -> "+row.Other, v)
		case "models":
			a.models[ModelSourceRequested].add(row.Label, v)
			a.models[ModelSourceUpstream].add(row.Other, v)
			a.models[ModelSourceMapping].add(row.Label+" -> "+row.Other, v)
		case "group":
			a.groups.add(row.GroupID, v)
			a.groupNames[row.GroupID] = row.Label
		case "trend":
			a.trend.add(row.Label, v)
		default:
			return fmt.Errorf("unknown usage report row %q", row.Kind)
		}
	}
	return nil
}

func reportEndpoints(d reportDimension[string]) []EndpointStat {
	out := make([]EndpointStat, 0, len(d))
	for name, v := range d {
		out = append(out, EndpointStat{Endpoint: name, Requests: v.Requests, TotalTokens: v.tokens(),
			Cost: v.Cost.InexactFloat64(), ActualCost: v.ActualCost.InexactFloat64(), AccountCost: v.AccountCost.InexactFloat64()})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Requests == out[j].Requests {
			return out[i].Endpoint < out[j].Endpoint
		}
		return out[i].Requests > out[j].Requests
	})
	return out
}

func (a *AdminReportAccumulator) Result(phases RequestPhaseAverages) AdminReportResult {
	t := a.total
	accountCost := t.AccountCost.InexactFloat64()
	s := AdminReportStats{
		RequestPhaseAverages: phases, TotalRequests: t.Requests, TotalInputTokens: t.Input, TotalOutputTokens: t.Output,
		TotalCacheCreationTokens: t.Creation, TotalCacheReadTokens: t.Read, TotalCacheTokens: t.Creation + t.Read, TotalTokens: t.tokens(),
		TotalCost: t.Cost.InexactFloat64(), TotalActualCost: t.ActualCost.InexactFloat64(), TotalAccountCost: &accountCost,
		Endpoints: reportEndpoints(a.inbound), UpstreamEndpoints: reportEndpoints(a.upstream), EndpointPaths: reportEndpoints(a.paths),
	}
	if t.DurationCount > 0 {
		s.AverageDurationMs = float64(t.DurationSum) / float64(t.DurationCount)
	}
	result := AdminReportResult{Stats: s, Trend: make([]TrendDataPoint, 0, len(a.trend)), Groups: make([]GroupStat, 0, len(a.groups)), Models: make(map[string][]ModelStat, 3)}
	for date, v := range a.trend {
		result.Trend = append(result.Trend, TrendDataPoint{Date: date, Requests: v.Requests, InputTokens: v.Input, OutputTokens: v.Output,
			CacheCreationTokens: v.Creation, CacheReadTokens: v.Read, TotalTokens: v.tokens(), Cost: v.Cost.InexactFloat64(), ActualCost: v.ActualCost.InexactFloat64()})
	}
	sort.Slice(result.Trend, func(i, j int) bool { return result.Trend[i].Date < result.Trend[j].Date })
	for id, v := range a.groups {
		result.Groups = append(result.Groups, GroupStat{GroupID: id, GroupName: a.groupNames[id], Requests: v.Requests, TotalTokens: v.tokens(),
			Cost: v.Cost.InexactFloat64(), ActualCost: v.ActualCost.InexactFloat64(), AccountCost: v.AccountCost.InexactFloat64()})
	}
	sort.Slice(result.Groups, func(i, j int) bool {
		if result.Groups[i].TotalTokens == result.Groups[j].TotalTokens {
			return result.Groups[i].GroupID < result.Groups[j].GroupID
		}
		return result.Groups[i].TotalTokens > result.Groups[j].TotalTokens
	})
	for source, dim := range a.models {
		out := make([]ModelStat, 0, len(dim))
		for name, v := range dim {
			out = append(out, ModelStat{Model: name, Requests: v.Requests, InputTokens: v.Input, OutputTokens: v.Output,
				CacheCreationTokens: v.Creation, CacheReadTokens: v.Read, TotalTokens: v.ModelTotal,
				Cost: v.Cost.InexactFloat64(), ActualCost: v.ActualCost.InexactFloat64(), AccountCost: v.AccountCost.InexactFloat64()})
		}
		sort.Slice(out, func(i, j int) bool {
			if out[i].TotalTokens == out[j].TotalTokens {
				return out[i].Model < out[j].Model
			}
			return out[i].TotalTokens > out[j].TotalTokens
		})
		result.Models[source] = out
	}
	return result
}
