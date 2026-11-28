package github

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/format/packfile"
	"github.com/go-git/go-git/v5/plumbing/protocol/packp"
	"github.com/go-git/go-git/v5/plumbing/protocol/packp/capability"
	"github.com/go-git/go-git/v5/plumbing/transport"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
	"github.com/go-git/go-git/v5/storage/memory"
)

// PushFastForward implements Publisher with one receive-pack request over
// smart HTTP: the command line carries expectedOldSHA (zero for creation)
// and newSHA, so the server itself refuses the update when the head is not
// expectedOldSHA (the semantics of `--force-with-lease=<branch>:<old>`),
// and the rulesets refuse a non-fast-forward. No `+` and no force flag is
// ever sent. The pack is read once locally first, so an unreadable pack or
// one without newSHA never reaches GitHub.
func (c *Client) PushFastForward(ctx context.Context, owner, repo, branch, expectedOldSHA, newSHA string, pack []byte) error {
	if err := checkPack(pack, newSHA); err != nil {
		return err
	}
	token, err := c.token(ctx, owner, repo)
	if err != nil {
		return err
	}
	report, err := c.receivePack(ctx, owner, repo, branch, expectedOldSHA, newSHA, pack, token)
	if err == nil {
		return nil
	}
	observed, exists, readErr := c.BranchHead(ctx, owner, repo, branch)
	if readErr != nil {
		return errors.Join(err, readErr)
	}
	return mapPushError(branch, expectedOldSHA, observed, exists, report, err)
}

// checkPack reads the pack into a throwaway store and requires newSHA to
// be a commit in it.
func checkPack(pack []byte, newSHA string) error {
	s := memory.NewStorage()
	if err := packfile.UpdateObjectStorage(s, bytes.NewReader(pack)); err != nil {
		return fmt.Errorf("%w: %v", ErrPackInvalid, err)
	}
	obj, err := s.EncodedObject(plumbing.CommitObject, plumbing.NewHash(newSHA))
	if err != nil || obj.Type() != plumbing.CommitObject {
		return fmt.Errorf("%w: commit %s is not in the pack", ErrPackInvalid, newSHA)
	}
	return nil
}

func (c *Client) receivePack(ctx context.Context, owner, repo, branch, oldSHA, newSHA string, pack []byte, token string) (string, error) {
	ep, err := transport.NewEndpoint(fmt.Sprintf("%s/%s/%s.git", c.gitBase(), owner, repo))
	if err != nil {
		return "", fmt.Errorf("github: endpoint: %w", err)
	}
	session, err := githttp.NewClient(c.http()).NewReceivePackSession(ep, &githttp.BasicAuth{Username: "x-access-token", Password: token})
	if err != nil {
		return "", fmt.Errorf("github: receive-pack session: %w", err)
	}
	defer session.Close()
	req := packp.NewReferenceUpdateRequest()
	req.Capabilities.Set(capability.ReportStatus)
	req.Capabilities.Set(capability.Agent, capability.DefaultAgent())
	old := plumbing.ZeroHash
	if oldSHA != "" {
		old = plumbing.NewHash(oldSHA)
	}
	req.Commands = []*packp.Command{{Name: plumbing.NewBranchReferenceName(branch), Old: old, New: plumbing.NewHash(newSHA)}}
	req.Packfile = io.NopCloser(bytes.NewReader(pack))
	status, err := session.ReceivePack(ctx, req)
	if err == nil {
		return "", nil
	}
	return reportText(status), err
}

func reportText(status *packp.ReportStatus) string {
	if status == nil {
		return ""
	}
	var parts []string
	if status.UnpackStatus != "" {
		parts = append(parts, "unpack "+status.UnpackStatus)
	}
	for _, cs := range status.CommandStatuses {
		parts = append(parts, cs.ReferenceName.String()+" "+cs.Status)
	}
	return strings.Join(parts, "; ")
}

// mapPushError turns a refused update into the port's errors from the
// head re-read after the refusal and the server's report.
func mapPushError(branch, expected, observed string, exists bool, report string, cause error) error {
	switch {
	case observed != expected || exists != (expected != ""):
		return &BranchMovedError{Branch: branch, Expected: expected, Observed: observed}
	case strings.Contains(report, "fast-forward"):
		return fmt.Errorf("%w: %s: %s", ErrNotFastForward, branch, report)
	case strings.Contains(report, "protected") || strings.Contains(report, "rule") || strings.Contains(report, "permission"):
		return fmt.Errorf("%w: %s: %s", ErrForbidden, branch, report)
	}
	return fmt.Errorf("%w: push %s: %v (%s)", ErrRemote, branch, cause, report)
}
