package main

// The shared PR cache: which PR each checkout's branch belongs to, and what
// each of those PRs is, in one file (prs.json in asmeta's state dir). asmeta
// is its only writer: one GitHub query per refresh for every branch of every
// workspace. The other tools only read it: asgoto shows the branch → PR
// association; asgotoissues and asgotopr, which find their PRs with their own
// searches, borrow the facts of a PR by its URL when the file saw a newer
// version of it (updated_at).
//
// Two maps, so a PR's identity never comes from a branch name alone:
//
//	branches[<head repo>][<branch>] = {url, checked_at}   url null: checked, no PR
//	pulls[<url>]                    = {repo, number, head, base, state, review, checks, mergeable, title, body, updated_at, checked_at}
//
// The head repo is the checkout's origin, "owner/repo" lowercased; a PR's
// repo is where it was opened (the upstream of a fork). state is normalized
// once: open | draft | merged | closed, draft only while open. review, checks
// and mergeable are what GitHub says of an open PR, normalized the same way
// (sharedPRReview, sharedPRChecks, sharedPRMergeable); "" when GitHub says
// nothing (no review rule, no checks, mergeability not computed yet). A file
// written before they existed reads with them empty.
//
// This file is the same in every tool of the family that shows PRs.

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
)

const (
	sharedPRVersion = 1
	// sharedPRKeep is how long an entry nobody checks any more is kept.
	sharedPRKeep = 30 * 24 * time.Hour
)

type sharedPR struct {
	Repo      string    `json:"repo"`
	Number    int       `json:"number"`
	Head      string    `json:"head"`
	Base      string    `json:"base"`
	State     string    `json:"state"`               // open | draft | merged | closed
	Review    string    `json:"review,omitempty"`    // approved | changes_requested | review_required | ""
	Checks    string    `json:"checks,omitempty"`    // success | failure | pending | ""
	Mergeable string    `json:"mergeable,omitempty"` // mergeable | conflicting | ""
	Title     string    `json:"title"`
	Body      string    `json:"body,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
	CheckedAt time.Time `json:"checked_at"`
}

type sharedBranch struct {
	URL       *string   `json:"url"`
	CheckedAt time.Time `json:"checked_at"`
}

type sharedPRs struct {
	Version            int       `json:"version"`
	LastQueryStartedAt time.Time `json:"last_query_started_at"`
	// AccountBackoff pauses one account's refreshes after its rate limit
	// ("" is the group with no mapped account). An old cache with the
	// former global backoff_until loads with no backoff, once, harmless.
	AccountBackoff map[string]time.Time               `json:"account_backoff,omitempty"`
	Branches       map[string]map[string]sharedBranch `json:"branches"`
	Pulls          map[string]sharedPR                `json:"pulls"`
}

// sharedPRFile is prs.json in asmeta's state dir, a sibling of this tool's
// own (stateDirFor resolves the same tree inside herdr and on its own).
func sharedPRFile() string {
	return filepath.Join(filepath.Dir(stateDirFor("asmeta")), pluginOwner+"asmeta", "prs.json")
}

func emptySharedPRs() sharedPRs {
	return sharedPRs{Version: sharedPRVersion, Branches: map[string]map[string]sharedBranch{}, Pulls: map[string]sharedPR{}}
}

// loadSharedPRs reads the file. A missing file, one that does not parse or
// has another version reads as empty, never as half a file.
func loadSharedPRs() sharedPRs {
	data, err := os.ReadFile(sharedPRFile())
	if err != nil {
		return emptySharedPRs()
	}
	return decodeSharedPRs(data)
}

func decodeSharedPRs(data []byte) sharedPRs {
	var s sharedPRs
	if json.Unmarshal(data, &s) != nil || s.Version != sharedPRVersion {
		return emptySharedPRs()
	}
	if s.Branches == nil {
		s.Branches = map[string]map[string]sharedBranch{}
	}
	if s.Pulls == nil {
		s.Pulls = map[string]sharedPR{}
	}
	return s
}

// branch is the PR of branch in the checkout whose origin is slug. checked is
// false when the branch was never checked; pr is nil when it was and has no
// PR. at is when it was checked.
func (s sharedPRs) branch(slug, branch string) (pr *sharedPR, checked bool, at time.Time) {
	b, ok := s.Branches[strings.ToLower(slug)][branch]
	if !ok {
		return nil, false, time.Time{}
	}
	if b.URL == nil {
		return nil, true, b.CheckedAt
	}
	p, ok := s.Pulls[*b.URL]
	if !ok {
		return nil, true, b.CheckedAt
	}
	return &p, true, b.CheckedAt
}

// ticketBranch is the branch of slug's checkout, other than own, that names
// ticket and has a PR: an open one first, else the newest. Some PRs are
// opened for a ticket from a branch the checkout is not on (an agent that
// names its branch claude/syf2-6811-..., while the checkout sits on
// SYF2-6811); asmeta stores that match like any other branch. "" and nil
// when there is none.
func (s sharedPRs) ticketBranch(slug, own, ticket string) (branch string, pr *sharedPR) {
	if ticket == "" {
		return "", nil
	}
	type cand struct {
		branch string
		pr     sharedPR
	}
	var cs []cand
	for b, e := range s.Branches[strings.ToLower(slug)] {
		if b == own || e.URL == nil || !ticketBranchMatch(b, ticket) {
			continue
		}
		if p, ok := s.Pulls[*e.URL]; ok {
			cs = append(cs, cand{b, p})
		}
	}
	if len(cs) == 0 {
		return "", nil
	}
	open := func(p sharedPR) bool { return p.State == "open" || p.State == "draft" }
	sort.Slice(cs, func(i, j int) bool {
		if open(cs[i].pr) != open(cs[j].pr) {
			return open(cs[i].pr)
		}
		if !cs[i].pr.UpdatedAt.Equal(cs[j].pr.UpdatedAt) {
			return cs[i].pr.UpdatedAt.After(cs[j].pr.UpdatedAt)
		}
		return cs[i].branch < cs[j].branch
	})
	return cs[0].branch, &cs[0].pr
}

// ticketBranchMatch says whether branch names ticket: case-insensitive, not
// glued to a letter or digit before it nor to a digit after it, so SYF2-637
// never matches syf2-6373.
func ticketBranchMatch(branch, ticket string) bool {
	if ticket == "" {
		return false
	}
	digit := func(c byte) bool { return c >= '0' && c <= '9' }
	alnum := func(c byte) bool { return digit(c) || c >= 'a' && c <= 'z' }
	b, t := strings.ToLower(branch), strings.ToLower(ticket)
	for i := 0; i <= len(b)-len(t); {
		j := strings.Index(b[i:], t)
		if j < 0 {
			return false
		}
		j += i
		end := j + len(t)
		if (j == 0 || !alnum(b[j-1])) && (end == len(b) || !digit(b[end])) {
			return true
		}
		i = j + 1
	}
	return false
}

// pull is the PR at url.
func (s sharedPRs) pull(url string) (sharedPR, bool) {
	p, ok := s.Pulls[url]
	return p, ok
}

// newerThan: the file saw a later version of the PR than t.
func (p sharedPR) newerThan(t time.Time) bool { return p.UpdatedAt.After(t) }

// sharedPRState normalizes GitHub's state and draft flag.
func sharedPRState(state string, isDraft bool) string {
	switch strings.ToUpper(state) {
	case "MERGED":
		return "merged"
	case "CLOSED":
		return "closed"
	}
	if isDraft {
		return "draft"
	}
	return "open"
}

// sharedPRReview normalizes GitHub's reviewDecision: APPROVED,
// CHANGES_REQUESTED, REVIEW_REQUIRED; anything else (null: the repo has no
// review rule) is "".
func sharedPRReview(decision string) string {
	switch strings.ToUpper(decision) {
	case "APPROVED":
		return "approved"
	case "CHANGES_REQUESTED":
		return "changes_requested"
	case "REVIEW_REQUIRED":
		return "review_required"
	}
	return ""
}

// sharedPRChecks normalizes the statusCheckRollup state of the head commit:
// SUCCESS; FAILURE and ERROR as failure; PENDING and EXPECTED as pending;
// "" without checks.
func sharedPRChecks(rollup string) string {
	switch strings.ToUpper(rollup) {
	case "SUCCESS":
		return "success"
	case "FAILURE", "ERROR":
		return "failure"
	case "PENDING", "EXPECTED":
		return "pending"
	}
	return ""
}

// sharedPRMergeable normalizes GitHub's mergeable: MERGEABLE, CONFLICTING;
// UNKNOWN (still computing) is "".
func sharedPRMergeable(mergeable string) string {
	switch strings.ToUpper(mergeable) {
	case "MERGEABLE":
		return "mergeable"
	case "CONFLICTING":
		return "conflicting"
	}
	return ""
}

// prSkipBranch: a branch whose PR is never looked up. A PR with that head is
// someone else's release train, and a detached head has no branch.
func prSkipBranch(b string) bool {
	switch b {
	case "", "main", "master", "develop":
		return true
	}
	return false
}

// ---- the writer's side (asmeta) ----

// sharedPRCheck is what one refresh learned about the branches of one head
// repo: branch → its PR's URL ("" = no PR), and the PRs themselves.
type sharedPRCheck struct {
	Branches map[string]string
	Pulls    map[string]sharedPR
}

// merge applies a refresh to s: every checked branch and PR is replaced, the
// rest kept, so a repo that failed this time, or one only another herdr
// session has, is never erased. Entries not checked for sharedPRKeep go.
func (s *sharedPRs) merge(checks map[string]sharedPRCheck, now time.Time) {
	for slug, c := range checks {
		slug = strings.ToLower(slug)
		if s.Branches[slug] == nil {
			s.Branches[slug] = map[string]sharedBranch{}
		}
		for b, url := range c.Branches {
			entry := sharedBranch{CheckedAt: now}
			if url != "" {
				u := url
				entry.URL = &u
			}
			s.Branches[slug][b] = entry
		}
		for url, p := range c.Pulls {
			p.CheckedAt = now
			s.Pulls[url] = p
		}
	}
	referenced := map[string]bool{}
	for slug, bs := range s.Branches {
		for b, e := range bs {
			if now.Sub(e.CheckedAt) > sharedPRKeep {
				delete(bs, b)
				continue
			}
			if e.URL != nil {
				referenced[*e.URL] = true
			}
		}
		if len(bs) == 0 {
			delete(s.Branches, slug)
		}
	}
	for url := range s.Pulls {
		if !referenced[url] {
			delete(s.Pulls, url)
		}
	}
}

// save writes s through a temporary file and a rename.
func (s sharedPRs) save() error {
	if s.Version != sharedPRVersion || s.Branches == nil || s.Pulls == nil {
		return errors.New("prs.json: refusing to write an incomplete document")
	}
	data, err := json.MarshalIndent(s, "", " ")
	if err != nil {
		return err
	}
	writeFileAtomic(sharedPRFile(), data)
	return nil
}

// lockSharedPRs takes the writer's lock (prs.lock next to the file), waiting
// up to wait for another writer to finish. The kernel releases it when the
// process ends, however it ends.
func lockSharedPRs(wait time.Duration) (unlock func(), err error) {
	path := filepath.Join(filepath.Dir(sharedPRFile()), "prs.lock")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(wait)
	for {
		if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil {
			return func() {
				syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
				f.Close()
			}, nil
		}
		if time.Now().After(deadline) {
			f.Close()
			return nil, errors.New("prs.lock: another refresh is still running")
		}
		time.Sleep(100 * time.Millisecond)
	}
}
