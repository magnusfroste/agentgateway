package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// One line per request in /data/usage-YYYY-MM.jsonl. What was asked and
// answered is never written: only who, which model, how long, how many
// tokens, and the start of an error.
type Record struct {
	Time             time.Time `json:"t"`
	Caller           string    `json:"caller"`
	Model            string    `json:"model"`
	Provider         string    `json:"provider,omitempty"`
	Path             string    `json:"path"`
	Status           int       `json:"status"`
	Stream           bool      `json:"stream,omitempty"`
	Ms               int64     `json:"ms"`
	FirstByteMs      int64     `json:"first_byte_ms,omitempty"`
	PromptTokens     int       `json:"prompt_tokens,omitempty"`
	CompletionTokens int       `json:"completion_tokens,omitempty"`
	Error            string    `json:"error,omitempty"`
}

type usageLog struct {
	dir string
	mu  sync.Mutex
}

func (u *usageLog) file(t time.Time) string {
	return filepath.Join(u.dir, "usage-"+t.UTC().Format("2006-01")+".jsonl")
}

func (u *usageLog) write(r Record) {
	line, _ := json.Marshal(r)
	fmt.Printf("%s %s %s %d %dms in=%d out=%d%s\n", r.Caller, r.Model, r.Path, r.Status, r.Ms,
		r.PromptTokens, r.CompletionTokens, errSuffix(r.Error))
	if u.dir == "" {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	f, err := os.OpenFile(u.file(r.Time), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		fmt.Fprintf(os.Stderr, "usage log: %v\n", err)
		return
	}
	f.Write(append(line, '\n'))
	f.Close()
}

func errSuffix(e string) string {
	if e == "" {
		return ""
	}
	return " err=" + e
}

type Totals struct {
	Requests         int   `json:"requests"`
	Errors           int   `json:"errors"`
	PromptTokens     int   `json:"prompt_tokens"`
	CompletionTokens int   `json:"completion_tokens"`
	AvgMs            int64 `json:"avg_ms"`
	sumMs            int64
}

func (t *Totals) add(r Record) {
	t.Requests++
	if r.Status >= 400 || r.Error != "" {
		t.Errors++
	}
	t.PromptTokens += r.PromptTokens
	t.CompletionTokens += r.CompletionTokens
	t.sumMs += r.Ms
	t.AvgMs = t.sumMs / int64(t.Requests)
}

type Summary struct {
	Since    time.Time          `json:"since"`
	Total    Totals             `json:"total"`
	ByCaller map[string]*Totals `json:"by_caller"`
	ByModel  map[string]*Totals `json:"by_model"`
}

// summary reads the months from since to now.
func (u *usageLog) summary(since, now time.Time) Summary {
	s := Summary{Since: since, ByCaller: map[string]*Totals{}, ByModel: map[string]*Totals{}}
	if u.dir == "" {
		return s
	}
	var files []string
	for m := time.Date(since.Year(), since.Month(), 1, 0, 0, 0, 0, time.UTC); !m.After(now); m = m.AddDate(0, 1, 0) {
		files = append(files, u.file(m))
	}
	sort.Strings(files)
	for _, name := range files {
		f, err := os.Open(name)
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 64*1024), 1024*1024)
		for sc.Scan() {
			var r Record
			if json.Unmarshal(sc.Bytes(), &r) != nil || r.Time.Before(since) {
				continue
			}
			s.Total.add(r)
			if s.ByCaller[r.Caller] == nil {
				s.ByCaller[r.Caller] = &Totals{}
			}
			s.ByCaller[r.Caller].add(r)
			if s.ByModel[r.Model] == nil {
				s.ByModel[r.Model] = &Totals{}
			}
			s.ByModel[r.Model].add(r)
		}
		f.Close()
	}
	return s
}

// An upstream error is logged by its start, with anything shaped like a key
// masked: some gateways quote the key they were given.
var secretRe = regexp.MustCompile(`(?i)(sk-|bearer\s+|key[=:]\s*)[A-Za-z0-9._*-]{4,}`)

func redact(s string) string {
	s = secretRe.ReplaceAllString(s, "${1}***")
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}
