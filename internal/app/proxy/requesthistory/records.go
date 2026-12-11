package requesthistory

import (
	"database/sql"
	"encoding/json"
	"net/url"
	"strings"

	"github.com/term-llm/term-llm/internal/app/proxy/pathpolicy"
	"github.com/term-llm/term-llm/internal/app/proxy/pricing"
	"github.com/term-llm/term-llm/internal/app/proxy/requestmeta"
	"github.com/term-llm/term-llm/internal/app/proxy/usagetap"
)

type Record struct {
	LegacyRelayPath       bool                       `json:"relay_path,omitempty"` // Before Path stored the actual relay path.
	Relay                 bool                       `json:"relay,omitempty"`
	Rule                  string                     `json:"rule,omitempty"`
	ClientValues          map[string]string          `json:"client_values,omitempty"`
	Upstream              string                     `json:"upstream,omitempty"`
	ResponseMeta          *usagetap.ResponseMetadata `json:"response_meta,omitempty"`
	RequestMeta           *requestmeta.Metadata      `json:"request_meta,omitempty"`
	Usage                 *usagetap.ObservedUsage    `json:"usage,omitempty"`
	Money                 *pricing.Money             `json:"money,omitempty"`
	SpeedTierBasis        string                     `json:"speed_tier_basis,omitempty"`
	Provider              string                     `json:"provider,omitempty"`
	App                   string                     `json:"app,omitempty"`
	ID                    string                     `json:"id"`
	Seq                   int64                      `json:"seq"`
	Started               int64                      `json:"started"`
	Ended                 int64                      `json:"ended"`
	CallerID              string                     `json:"caller_id"`
	CallerName            string                     `json:"caller_name"`
	Tag                   string                     `json:"tag,omitempty"`
	Route                 string                     `json:"route"`
	Revision              int64                      `json:"revision"`
	Method                string                     `json:"method"`
	Path                  string                     `json:"path"`
	LocalPrefix           string                     `json:"local_prefix"`
	Peer                  string                     `json:"peer"`
	Status                int                        `json:"status"`
	Outcome               string                     `json:"outcome"`
	Sent                  int64                      `json:"sent"`
	Received              int64                      `json:"received"`
	HeaderMS              int64                      `json:"header_ms"`
	FirstByteMS           int64                      `json:"first_byte_ms"`
	TotalMS               int64                      `json:"total_ms"`
	UpstreamID            string                     `json:"upstream_id"`
	WebSocketConnectionID string                     `json:"websocket_connection_id,omitempty"`
}

// SetRelayMatch stores redacted metadata and returns the actual match for admission.
func (r *Record) SetRelayMatch(origin, escapedPath string, allow []string, redact func(string) string) string {
	r.Relay, r.Upstream, r.Rule = true, redact(origin), "(denied)"
	entry := pathpolicy.MatchedEntry(allow, r.Method, escapedPath)
	if entry != "" {
		r.Rule = redact(entry)
	}
	return entry
}

// SetRelayClientValues snapshots approved header values after admission. It is
// passed only grant slots, never caller headers or fixed substitutions.
func (r *Record) SetRelayClientValues(values map[string]string, redact func(string) string) {
	if len(values) == 0 {
		return
	}
	r.ClientValues = make(map[string]string, len(values))
	for name, value := range values {
		r.ClientValues[name] = redact(value)
	}
}

func Read(db *sql.DB, q url.Values, limit int) ([]Record, int64, error) {
	where, args, err := Where(q)
	if err != nil {
		return nil, 0, err
	}
	args = append(args, limit+1)
	rows, err := db.Query("SELECT seq,data FROM requests WHERE "+where+" ORDER BY seq DESC LIMIT ?", args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	return readRequestRecords(rows, limit)
}

func readRequestRecords(rows *sql.Rows, limit int) ([]Record, int64, error) {
	out := []Record{}
	var next int64
	for rows.Next() {
		var seq int64
		var data string
		if err := rows.Scan(&seq, &data); err != nil {
			return nil, 0, err
		}
		if len(out) == limit {
			next = out[len(out)-1].Seq
			break
		}
		var r Record
		if err := json.Unmarshal([]byte(data), &r); err != nil {
			return nil, 0, err
		}
		r.Seq = seq
		if r.LegacyRelayPath {
			// Old relay records only kept the matched pattern. Never present it as the actual path.
			r.Relay, r.LegacyRelayPath = true, false
			r.Rule, r.Path = r.Path, ""
			if r.Rule != "" && r.Rule != "(denied)" {
				r.Rule = r.Method + " " + r.Rule
			}
		} else if !strings.HasPrefix(r.Path, "/") {
			r.Path = "/" + r.Path
		}
		out = append(out, r)
	}
	return out, next, rows.Err()
}

const RetainRequestsQuery = "DELETE FROM requests WHERE seq IN (SELECT seq FROM requests WHERE started<? ORDER BY started,seq LIMIT 500)"
