package gate

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/delty/landline/internal/store"
)

// Price is in US dollars for one million tokens.
type Price struct{ In, Out float64 }

// Prices is the one place for model prices. The first prefix that matches the model name wins, so put a
// longer prefix before a shorter one. These are estimates for the spend cap, not a bill: edit them when a
// price changes. A model that is not listed uses DefaultPrice, which is high on purpose. The provider
// "command" always costs 0.
var Prices = []struct {
	Prefix string
	Price
}{
	{"claude-haiku", Price{1, 5}},
	{"claude-sonnet", Price{3, 15}},
	{"claude-opus", Price{15, 75}},
	{"gpt-5-nano", Price{0.05, 0.40}},
	{"gpt-5-mini", Price{0.25, 2}},
	{"gpt-5", Price{1.25, 10}},
}

var DefaultPrice = Price{15, 75}

// Estimate is the cost of one call. A token is counted as 4 characters.
func Estimate(provider, model string, inChars, outChars int) float64 {
	if provider == "command" {
		return 0
	}
	p := DefaultPrice
	for _, x := range Prices {
		if strings.HasPrefix(strings.ToLower(model), x.Prefix) {
			p = x.Price
			break
		}
	}
	tok := func(chars int) float64 { return float64((chars + 3) / 4) }
	return (tok(inChars)*p.In + tok(outChars)*p.Out) / 1e6
}

// Spend is the ledger in <home>/gate-spend.json. Days and months are in local time.
type Spend struct {
	Day       string  `json:"day"`
	DayUSD    float64 `json:"day_usd"`
	Month     string  `json:"month"`
	MonthUSD  float64 `json:"month_usd"`
	NoticeDay string  `json:"notice_day,omitempty"` // the day the cap notice was last logged
}

func SpendPath() string { return filepath.Join(store.Home(), "gate-spend.json") }

var spendMu sync.Mutex
var now = time.Now // a test moves the clock

// loadSpend reads the ledger and starts a new day or month when the date has changed. Call with spendMu held.
func loadSpend() Spend {
	var s Spend
	if b, err := os.ReadFile(SpendPath()); err == nil {
		json.Unmarshal(b, &s)
	}
	t := now()
	if d := t.Format("2006-01-02"); s.Day != d {
		s.Day, s.DayUSD = d, 0
	}
	if m := t.Format("2006-01"); s.Month != m {
		s.Month, s.MonthUSD = m, 0
	}
	return s
}

func saveSpend(s Spend) {
	b, _ := json.Marshal(s)
	tmp := SpendPath() + ".tmp"
	if os.WriteFile(tmp, b, 0o600) == nil {
		os.Rename(tmp, SpendPath())
	}
}

// CurrentSpend is the estimated spend today and this month.
func CurrentSpend() Spend {
	spendMu.Lock()
	defer spendMu.Unlock()
	return loadSpend()
}

func addSpend(usd float64) {
	if usd <= 0 {
		return
	}
	spendMu.Lock()
	defer spendMu.Unlock()
	s := loadSpend()
	s.DayUSD = math.Round((s.DayUSD+usd)*1e8) / 1e8
	s.MonthUSD = math.Round((s.MonthUSD+usd)*1e8) / 1e8
	saveSpend(s)
}

// capReached returns the date the cap ends on ("" when no cap is reached) and whether the caller must log
// the notice: true once per day.
func capReached(cfg Config) (until string, notice bool) {
	if cfg.Provider == "command" || (cfg.DailyUSD <= 0 && cfg.MonthlyUSD <= 0) {
		return "", false
	}
	spendMu.Lock()
	defer spendMu.Unlock()
	s := loadSpend()
	t := now()
	switch {
	case cfg.MonthlyUSD > 0 && s.MonthUSD >= cfg.MonthlyUSD:
		until = time.Date(t.Year(), t.Month()+1, 1, 0, 0, 0, 0, t.Location()).Format("2006-01-02")
	case cfg.DailyUSD > 0 && s.DayUSD >= cfg.DailyUSD:
		until = time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, t.Location()).Format("2006-01-02")
	default:
		return "", false
	}
	if s.NoticeDay != s.Day {
		s.NoticeDay, notice = s.Day, true
		saveSpend(s)
	}
	return until, notice
}
