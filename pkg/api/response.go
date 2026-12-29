package api

import (
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/common"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/puzzle"
)

type edgeJWK struct {
	Kty string `json:"kty"`
	Crv string `json:"crv"`
	Alg string `json:"alg"`
	Use string `json:"use"`
	Kid string `json:"kid"`
	X   string `json:"x"`
	Y   string `json:"y"`
}

//easyjson:json
type EdgeJWKS struct {
	Keys []edgeJWK `json:"keys"`
}

//easyjson:json
type VerificationResponse struct {
	Success   bool               `json:"success"`
	Code      puzzle.VerifyError `json:"code"`
	Origin    string             `json:"origin,omitempty"`
	Timestamp *common.JSONTime   `json:"timestamp,omitempty"`
	EdgeToken string             `json:"edge_token,omitempty"`
}

//easyjson:json
type VerifyResponseRecaptchaV2 struct {
	Success     bool            `json:"success"`
	ErrorCodes  []string        `json:"error-codes,omitempty"`
	ChallengeTS common.JSONTime `json:"challenge_ts"`
	Hostname    string          `json:"hostname"`
}

//easyjson:json
type VerifyResponseRecaptchaV3 struct {
	VerifyResponseRecaptchaV2
	Score  float64 `json:"score"`
	Action string  `json:"action"`
}

//easyjson:json
type ResponseMetadata struct {
	Code        common.StatusCode `json:"code"`
	RequestID   string            `json:"request_id,omitempty"`
	Description string            `json:"description,omitempty"`
}

//easyjson:json
type APIResponse struct {
	Meta       ResponseMetadata `json:"meta"`
	Data       interface{}      `json:"data,omitempty"`
	Pagination *Pagination      `json:"pagination,omitempty"`
}

//easyjson:json
type Pagination struct {
	Page    int  `json:"page"`
	PerPage int  `json:"per_page"`
	HasMore bool `json:"has_more"`
}

type apiOrgInput struct {
	ID   string `json:"id,omitempty"`
	Name string `json:"name,omitempty"`
}

//easyjson:json
type apiOrgOutput struct {
	Name string `json:"name"`
	ID   string `json:"id"`
}

//easyjson:json
type apiOrgPropertyOutput struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Sitekey string `json:"sitekey"`
}

// apiPropertySettings is shared between create and update inputs. The
// presence-tracking pointer fields (Level, Growth, ValiditySeconds,
// MaxReplayCount, AllowSubdomains, AllowLocalhost, EdgeTokenValiditySeconds)
// distinguish "omitted" (nil) from an explicit zero/false/empty value so that
// the update path can preserve stored values for omitted fields instead of
// silently resetting them. The create path fills nil pointers with the
// create-time defaults via applyCreateDefaults before building DB params.
type apiPropertySettings struct {
	Name                     string  `json:"name"`
	Challenge                string  `json:"challenge,omitempty"`
	Level                    *int    `json:"level,omitempty"`
	Growth                   *string `json:"growth,omitempty"`
	ValiditySeconds          *int    `json:"validity_seconds,omitempty"`
	EdgeTokenValiditySeconds *int    `json:"edge_token_validity_seconds,omitempty"`
	MaxReplayCount           *int    `json:"max_replay_count,omitempty"`
	AllowSubdomains          *bool   `json:"allow_subdomains,omitempty"`
	AllowLocalhost           *bool   `json:"allow_localhost,omitempty"`
}

type apiCreatePropertyInput struct {
	apiPropertySettings
	Domain string `json:"domain"`
}

type apiUpdatePropertyInput struct {
	apiPropertySettings
	ID string `json:"id"`
}

//easyjson:json
type operationResult struct {
	Code common.StatusCode `json:"code"`
}

//easyjson:json
type apiAsyncTaskOutput struct {
	ID string `json:"id"`
}

//easyjson:json
type apiAsyncTaskResultOutput struct {
	ID       string      `json:"id"`
	Finished bool        `json:"finished"`
	Result   interface{} `json:"result"`
}

//easyjson:json
type apiPropertyOutput struct {
	ID                       string `json:"id"`
	Name                     string `json:"name"`
	Challenge                string `json:"challenge"`
	Domain                   string `json:"domain"`
	Sitekey                  string `json:"sitekey"`
	Level                    int    `json:"level,omitempty"`
	Growth                   string `json:"growth,omitempty"`
	ValiditySeconds          int    `json:"validity_seconds,omitempty"`
	EdgeTokenValiditySeconds int    `json:"edge_token_validity_seconds"`
	MaxReplayCount           int    `json:"max_replay_count,omitempty"`
	AllowSubdomains          bool   `json:"allow_subdomains,omitempty"`
	AllowLocalhost           bool   `json:"allow_localhost,omitempty"`
}

type apiStatsPoint map[string]int

type apiPropertyStatsOutput struct {
	Requested []apiStatsPoint `json:"requested"`
	Verified  []apiStatsPoint `json:"verified"`
	Failed    []apiStatsPoint `json:"failed"`
}

type apiPropertyRequesterStatsOutput struct {
	Requesters     []common.RequesterStat `json:"requesters"`
	UniqueClients  uint64                 `json:"uniqueClients"`
	UniqueNetworks uint64                 `json:"uniqueNetworks"`
}
