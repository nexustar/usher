package agy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"time"

	"github.com/nexustar/usher/pkg/backend"
)

var usageProbeTimeout = 30 * time.Second

// usageReport is `agy -p /usage --output-format json`, which answers
// without a turn, quota or conversation.
type usageReport struct {
	Status  string `json:"status"`
	Command struct {
		Data struct {
			Groups []struct {
				Name    string        `json:"name"`
				Buckets []usageBucket `json:"buckets"`
			} `json:"groups"`
		} `json:"data"`
	} `json:"command"`
}

type usageBucket struct {
	Name      string    `json:"name"`
	Window    string    `json:"window"`
	Remaining float64   `json:"remaining_fraction"`
	ResetTime time.Time `json:"reset_time"`
}

var windowSpan = regexp.MustCompile(`^(\d+)\s*-?\s*(m|min|minute|h|hour|d|day)s?$`)

// windowMinutes reads agy's window name; 0 when it names none usher knows.
func windowMinutes(w string) int {
	switch w {
	case "hourly":
		return 60
	case "daily":
		return 24 * 60
	case "weekly":
		return 7 * 24 * 60
	}
	m := windowSpan.FindStringSubmatch(w)
	if m == nil {
		return 0
	}
	n, _ := strconv.Atoi(m[1])
	switch m[2][0] {
	case 'h':
		return n * 60
	case 'd':
		return n * 24 * 60
	}
	return n
}

func (rep usageReport) usage() backend.Usage {
	u := backend.Usage{Windows: []backend.UsageWindow{}}
	groups := rep.Command.Data.Groups
	for _, g := range groups {
		for _, b := range g.Buckets {
			minutes := windowMinutes(b.Window)
			if minutes == 0 {
				continue
			}
			w := backend.UsageWindow{Minutes: minutes, UsedPercent: (1 - b.Remaining) * 100, ResetsAt: b.ResetTime}
			// A group is a set of models sharing a limit; name it only when
			// there is more than one.
			if len(groups) > 1 {
				w.Model = g.Name
			}
			u.Windows = append(u.Windows, w)
		}
	}
	return u
}

// exhausted is when the empty bucket refills: the limit a refused turn hit.
// Zero when none is empty, as after a rate limit that is not the account's.
func (rep usageReport) exhausted() time.Time {
	var at time.Time
	least := 2.0
	for _, g := range rep.Command.Data.Groups {
		for _, b := range g.Buckets {
			if b.ResetTime.IsZero() {
				continue
			}
			if b.Remaining < least || (b.Remaining == least && b.ResetTime.After(at)) {
				least, at = b.Remaining, b.ResetTime
			}
		}
	}
	if least > 0.01 {
		return time.Time{}
	}
	return at
}

func (r *Runtime) readUsage(ctx context.Context) (usageReport, error) {
	ctx, cancel := context.WithTimeout(ctx, usageProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, r.bin, "-p", "/usage", "--output-format", "json")
	cmd.Dir, _ = os.UserHomeDir()
	out, err := cmd.Output()
	if err != nil {
		return usageReport{}, fmt.Errorf("agy /usage: %w", err)
	}
	var rep usageReport
	if err := json.Unmarshal(out, &rep); err != nil {
		return usageReport{}, fmt.Errorf("agy /usage: %w", err)
	}
	if rep.Status != "SUCCESS" {
		return rep, fmt.Errorf("agy /usage: status %q", rep.Status)
	}
	return rep, nil
}

var _ backend.UsageProvider = (*Runtime)(nil)

// Usage reports the account's limits; only refresh runs agy.
func (r *Runtime) Usage(ctx context.Context, refresh bool) (backend.Usage, error) {
	if _, err := exec.LookPath(r.bin); err != nil {
		return backend.Usage{}, backend.ErrNoUsage
	}
	return r.usage.Get(ctx, refresh, func(ctx context.Context) (backend.Usage, error) {
		rep, err := r.readUsage(ctx)
		if err != nil {
			return backend.Usage{}, err
		}
		u := rep.usage()
		// /usage answers only a Google sign-in, whose tier is the subscription.
		u.Account = &backend.Account{SignedIn: true, Method: "google", Plan: r.plan()}
		u.Plan = u.Account.Plan
		return u, nil
	})
}

// limitReset is when the limit that refused a turn resets, or zero.
func (r *Runtime) limitReset(ctx context.Context) time.Time {
	rep, err := r.readUsage(context.WithoutCancel(ctx))
	if err != nil {
		r.logger.Warn("usage limit reset unknown", "err", err)
		return time.Time{}
	}
	at := rep.exhausted()
	if !at.After(time.Now()) {
		return time.Time{}
	}
	return at
}

var quotaPattern = regexp.MustCompile(`(?i)exhausted your quota|resource.?exhausted|quota exceeded|usage limit|weekly limit`)

// quotaError reports an error that says the account's limit refused the turn.
func quotaError(msg string) bool { return quotaPattern.MatchString(msg) }

// sessionMeta is the Antigravity part of a session result's _meta.
type sessionMeta struct {
	Antigravity struct {
		Tier struct {
			Name string `json:"name"`
		} `json:"tier"`
	} `json:"antigravity"`
}

func (r *Runtime) notePlan(raw json.RawMessage) {
	var m sessionMeta
	if len(raw) == 0 || json.Unmarshal(raw, &m) != nil || m.Antigravity.Tier.Name == "" {
		return
	}
	r.mu.Lock()
	r.tier = m.Antigravity.Tier.Name
	r.mu.Unlock()
}

func (r *Runtime) plan() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.tier
}

var errNoTurn = errors.New("no agy turn is running")
