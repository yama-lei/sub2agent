package github

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"strconv"
	"strings"
)

type wireAuthor struct {
	Login string `json:"login"`
}

type wireComment struct {
	ID                int64      `json:"id"`
	User              wireAuthor `json:"user"`
	AuthorAssociation string     `json:"author_association"`
	Body              string     `json:"body"`
	Path              string     `json:"path"`
	Line              *int       `json:"line"`
	OriginalLine      *int       `json:"original_line"`
	State             string     `json:"state"`
	CreatedAt         string     `json:"created_at"`
	SubmittedAt       string     `json:"submitted_at"`
	HTMLURL           string     `json:"html_url"`
}

func (w wireComment) comment(kind string) Comment {
	c := Comment{ID: w.ID, Author: w.User.Login, AuthorAssociation: w.AuthorAssociation, Body: w.Body,
		Path: w.Path, Kind: kind, State: w.State, CreatedAt: w.CreatedAt, URL: w.HTMLURL}
	if c.CreatedAt == "" {
		c.CreatedAt = w.SubmittedAt
	}
	if w.Line != nil {
		c.Line = *w.Line
	} else if w.OriginalLine != nil {
		c.Line = *w.OriginalLine
	}
	return c
}

// PullActivity returns the pull request, the checks on its head commit and its
// comments and reviews, oldest first.
func (c *Client) PullActivity(ctx context.Context, token, owner, repo string, number int) (Activity, error) {
	a := Activity{Checks: []Check{}, Comments: []Comment{}}
	p, err := repoPath(owner, repo)
	if err != nil {
		return a, err
	}
	w, err := c.wirePull(ctx, token, p, number)
	if err != nil {
		return a, err
	}
	a.Pull = w.pull()
	if a.Checks, err = c.checks(ctx, token, p, w.Head.SHA); err != nil {
		return a, err
	}
	n := strconv.Itoa(number)
	for _, src := range []struct{ path, kind string }{
		{p + "/issues/" + n + "/comments", "comment"},
		{p + "/pulls/" + n + "/reviews", "review"},
		{p + "/pulls/" + n + "/comments", "review_comment"},
	} {
		err := pages(ctx, c, token, src.path+"?per_page=100", func(page []wireComment) {
			for _, wc := range page {
				// Unsubmitted reviews are drafts; empty "commented" reviews only wrap line comments.
				if src.kind == "review" && (wc.State == "PENDING" || (wc.State == "COMMENTED" && wc.Body == "")) {
					continue
				}
				a.Comments = append(a.Comments, wc.comment(src.kind))
			}
		})
		if err != nil {
			return a, err
		}
	}
	sort.SliceStable(a.Comments, func(i, j int) bool { return a.Comments[i].CreatedAt < a.Comments[j].CreatedAt })
	return a, nil
}

// checks merges check runs and commit statuses. A token may lack permission for
// one of the two; that is tolerated only if the other can be read.
func (c *Client) checks(ctx context.Context, token, repoPath, sha string) ([]Check, error) {
	out := []Check{}
	if !oidOK(sha) {
		return out, errors.New("github: pull request has no head commit")
	}
	runsErr := pages(ctx, c, token, repoPath+"/commits/"+sha+"/check-runs?per_page=100", func(page struct {
		CheckRuns []struct {
			Name       string `json:"name"`
			Status     string `json:"status"`
			Conclusion string `json:"conclusion"`
			HTMLURL    string `json:"html_url"`
		} `json:"check_runs"`
	}) {
		for _, r := range page.CheckRuns {
			out = append(out, Check{Name: r.Name, Status: r.Status, Conclusion: r.Conclusion, URL: r.HTMLURL})
		}
	})
	if runsErr != nil && !noPermission(runsErr) {
		return out, runsErr
	}
	statusErr := pages(ctx, c, token, repoPath+"/commits/"+sha+"/status?per_page=100", func(page struct {
		Statuses []struct {
			Context   string `json:"context"`
			State     string `json:"state"`
			TargetURL string `json:"target_url"`
		} `json:"statuses"`
	}) {
		for _, s := range page.Statuses {
			ck := Check{Name: s.Context, Status: "completed", Conclusion: s.State, URL: s.TargetURL}
			switch s.State {
			case "pending":
				ck.Status, ck.Conclusion = "in_progress", ""
			case "error":
				ck.Conclusion = "failure"
			}
			out = append(out, ck)
		}
	})
	if statusErr != nil && (!noPermission(statusErr) || runsErr != nil) {
		return out, statusErr
	}
	return out, nil
}

func noPermission(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Status == http.StatusForbidden && strings.Contains(e.Message, "not accessible")
}
