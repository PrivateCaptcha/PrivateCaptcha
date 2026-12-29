package portal

import "github.com/PrivateCaptcha/PrivateCaptcha/pkg/common"

//easyjson:json
type PropertyStatsPoint struct {
	Timestamp int64 `json:"timestamp"`
	Requested int   `json:"requested"`
	Verified  int   `json:"verified"`
	Failed    int   `json:"failed"`
}

//easyjson:json
type PropertyStatsResponse struct {
	Data []PropertyStatsPoint `json:"data"`
}

//easyjson:json
type PropertyUserAgentStatsResponse struct {
	Browsers      []common.UserAgentCount `json:"browsers"`
	OSes          []common.UserAgentCount `json:"oses"`
	Devices       []common.UserAgentCount `json:"devices"`
	UniqueClients uint64                  `json:"uniqueClients"`
}

//easyjson:json
type PropertyRequesterStatsResponse struct {
	Requesters     []common.RequesterStat `json:"requesters"`
	UniqueNetworks uint64                 `json:"uniqueNetworks"`
	UniqueClients  uint64                 `json:"uniqueClients"`
}

//easyjson:json
type FormStatsPoint struct {
	Date  int64 `json:"x"`
	Value int   `json:"y"`
}

//easyjson:json
type FormStatsResponse struct {
	Success []*FormStatsPoint `json:"success"`
	Failure []*FormStatsPoint `json:"failure"`
}

//easyjson:json
type AccountStatsPoint struct {
	Date   int64 `json:"x"`
	Value  int   `json:"y"`
	Series int   `json:"s"`
}

//easyjson:json
type AccountStatsRawPoint struct {
	OrgID int32
	Date  int64
	Value int
}

//easyjson:json
type AccountStatsSeries struct {
	Name  string `json:"name"`
	Index int    `json:"index"`
}

//easyjson:json
type AccountStatsResponse struct {
	Series []*AccountStatsSeries `json:"series"`
	Data   []*AccountStatsPoint  `json:"data"`
}

//easyjson:json
type PropertyRuleStatsPoint struct {
	Date  int64 `json:"x"`
	Value int   `json:"y"`
}

//easyjson:json
type PropertyRuleStatsResponse struct {
	Usage  []*PropertyRuleStatsPoint `json:"usage"`
	Series []*AccountStatsSeries     `json:"series"`
	Data   []*AccountStatsPoint      `json:"data"`
}

type OrgStatsPoint = AccountStatsPoint
type OrgStatsSeries = AccountStatsSeries
type OrgStatsResponse = AccountStatsResponse
