package github

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
)

// Event is what a webhook delivery says should be re-checked.
type Event struct {
	Repo        string `json:"repo"` // "owner/name"
	PullNumbers []int  `json:"pull_numbers"`
	Branch      string `json:"branch"`
}

// VerifyWebhook checks an X-Hub-Signature-256 header. An empty secret never verifies.
func VerifyWebhook(secret, body []byte, signature256 string) bool {
	hexSig, ok := strings.CutPrefix(signature256, "sha256=")
	if !ok || len(secret) == 0 {
		return false
	}
	sig, err := hex.DecodeString(hexSig)
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write(body)
	return hmac.Equal(sig, mac.Sum(nil))
}

// ParseWebhook extracts the repository, pull requests and branch from a
// delivery (event is X-GitHub-Event). It reports false for other events and for
// payloads that name neither a pull request nor a branch. Call VerifyWebhook first.
func ParseWebhook(event string, body []byte) (Event, bool) {
	type fullName struct {
		FullName string `json:"full_name"`
	}
	type pull struct {
		Number int `json:"number"`
		Head   struct {
			Ref  string    `json:"ref"`
			Repo *fullName `json:"repo"`
		} `json:"head"`
	}
	type ci struct {
		HeadBranch   string `json:"head_branch"`
		PullRequests []pull `json:"pull_requests"`
		CheckSuite   *struct {
			HeadBranch string `json:"head_branch"`
		} `json:"check_suite"`
	}
	var p struct {
		Repository  fullName `json:"repository"`
		PullRequest *pull    `json:"pull_request"`
		Issue       *struct {
			Number      int              `json:"number"`
			PullRequest *json.RawMessage `json:"pull_request"`
		} `json:"issue"`
		CheckRun    *ci    `json:"check_run"`
		CheckSuite  *ci    `json:"check_suite"`
		WorkflowRun *ci    `json:"workflow_run"`
		Ref         string `json:"ref"`
		Branches    []struct {
			Name string `json:"name"`
		} `json:"branches"`
	}
	if json.Unmarshal(body, &p) != nil || p.Repository.FullName == "" {
		return Event{}, false
	}
	e := Event{Repo: p.Repository.FullName}
	var run *ci
	switch event {
	case "pull_request", "pull_request_review", "pull_request_review_comment", "pull_request_review_thread":
		if pr := p.PullRequest; pr != nil && pr.Number > 0 {
			e.PullNumbers = []int{pr.Number}
			// A fork's branch name must not be mistaken for one of this repository's.
			if pr.Head.Repo != nil && strings.EqualFold(pr.Head.Repo.FullName, e.Repo) {
				e.Branch = pr.Head.Ref
			}
		}
	case "issue_comment":
		if i := p.Issue; i != nil && i.PullRequest != nil && i.Number > 0 {
			e.PullNumbers = []int{i.Number}
		}
	case "check_run":
		run = p.CheckRun
	case "check_suite":
		run = p.CheckSuite
	case "workflow_run":
		run = p.WorkflowRun
	case "status":
		if len(p.Branches) > 0 {
			e.Branch = p.Branches[0].Name
		}
	case "push":
		if branch, ok := strings.CutPrefix(p.Ref, "refs/heads/"); ok {
			e.Branch = branch
		}
	}
	if run != nil {
		e.Branch = run.HeadBranch
		if e.Branch == "" && run.CheckSuite != nil {
			e.Branch = run.CheckSuite.HeadBranch
		}
		for _, pr := range run.PullRequests {
			if pr.Number > 0 {
				e.PullNumbers = append(e.PullNumbers, pr.Number)
			}
		}
	}
	if len(e.PullNumbers) == 0 && e.Branch == "" {
		return Event{}, false
	}
	return e, true
}
