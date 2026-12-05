package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"
)

// BranchTip is the observed commit identity and its committer-supplied date.
type BranchTip struct {
	SHA         string
	CommittedAt time.Time
}

// BranchHead reads the tip's SHA and committer date, using the client's ETag/body cache.
// A branch not created yet (404) has no commit: the zero tip. Other failures must not
// be mistaken for inactivity. The date is commit metadata, not the time we read it.
func (c *Client) BranchHead(ctx context.Context, repo Repo, branch string) (BranchTip, error) {
	var out struct {
		Commit struct {
			SHA    string
			Commit struct {
				Committer struct{ Date time.Time }
			}
		}
	}
	_, err := c.rest(ctx, http.MethodGet, repo.path()+"/branches/"+url.PathEscape(branch), nil, &out)
	var api *Error
	if errors.As(err, &api) && api.Status == http.StatusNotFound {
		return BranchTip{}, nil
	}
	if err != nil {
		return BranchTip{}, err
	}
	if out.Commit.SHA == "" || out.Commit.Commit.Committer.Date.IsZero() {
		return BranchTip{}, fmt.Errorf("github: branch %s has no SHA or committer date", branch)
	}
	return BranchTip{SHA: out.Commit.SHA, CommittedAt: out.Commit.Commit.Committer.Date}, nil
}
