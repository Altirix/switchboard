// Package relayapi is the contract between the gateway and the relay (docs/design.md, section 8.4). It holds only
// types, so that the relay imports no part of the gateway. The relay pulls from the gateway:
//
//	GET  /v1/projects                the projects whose kind uses the relay
//	GET  /v1/commands?after=N        long-poll of the commands of the outbox after ID N
//	GET  /v1/policy?project=&branch= the gate policy of one branch, which may only narrow the relay's own
//	POST /v1/reports                 the relay's report on a command, a sync or a push
//	     /v1/git/<project>/cache.git git smart HTTP for the project's cache
package relayapi

import (
	"crypto/sha256"
	"encoding/hex"
)

// Project is a project as the relay sees it. ID is made when the project is made and never used again, so that a
// new project with the name of a removed one does not get its deploy key.
type Project struct {
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	Repo       string   `json:"repo"`
	BaseBranch string   `json:"baseBranch"`
	Protected  []string `json:"protected"`
}

// The command types of the outbox. The gateway writes each one in the same transaction as the change that causes it.
const (
	// CommandSync asks the relay to fetch the project's remote into the cache. A project that is new or changed
	// gets one too.
	CommandSync = "sync"
	// CommandPush asks the relay to push a session branch.
	CommandPush = "push"
	// CommandAccessCheck asks the relay to check the deploy key's access to the remote.
	CommandAccessCheck = "access_check"
	// CommandRotateKey asks the relay to delete the project's deploy key and make a new one.
	CommandRotateKey = "rotate_key"
)

// Command is one request of the outbox.
type Command struct {
	ID      int64  `json:"id"`
	Type    string `json:"type"`
	Project string `json:"project"`
	Branch  string `json:"branch,omitempty"`
}

// Commands is the reply to GET /v1/commands. It is empty when the long poll ended with no command.
type Commands struct {
	Commands []Command `json:"commands"`
}

// The report types.
const (
	// ReportSynced: the cache holds the remote's base branch at Commit. With no Commit, the sync failed and Detail
	// says why.
	ReportSynced = "synced"
	// ReportPushed: Branch reached the remote at Commit.
	ReportPushed = "branch_pushed"
	// ReportRefused: the gate or the remote refused Branch at Commit. Detail says why.
	ReportRefused = "push_refused"
	// ReportDeployKey: Detail is the project's public deploy key.
	ReportDeployKey = "deploy_key"
	// ReportAccessChecked: Detail is the result, then a colon and the reason when it failed.
	ReportAccessChecked = "access_checked"
	// ReportRotationFailed: the relay made no new key. Detail is the reason.
	ReportRotationFailed = "key_rotation_failed"
	// ReportDone: the relay did the command and has nothing else to report, such as a push of a branch with no new
	// commit.
	ReportDone = "done"
)

// The results of an access check.
const (
	AccessOK       = "ok"
	AccessReadOnly = "read_only"
	AccessRefused  = "refused"
)

// Report is what the relay posts to /v1/reports.
type Report struct {
	Type    string `json:"type"`
	Project string `json:"project"`
	Branch  string `json:"branch,omitempty"`
	Commit  string `json:"commit,omitempty"`
	Detail  string `json:"detail,omitempty"`
	// Command is the ID of the command that the report answers, or 0. The gateway removes that command from the
	// outbox in the same transaction as the report's change.
	Command int64 `json:"command,omitempty"`
}

// HeaderRemote names the remote that a sync read, on a push to the cache. It is RemoteID of the repo, so that a sync
// of an old repo cannot fill the cache of a changed project.
const HeaderRemote = "X-Switchboard-Remote"

// RemoteID is the value of HeaderRemote for a repo. It is a hash, so the header never holds the URL's own text.
func RemoteID(repo string) string {
	sum := sha256.Sum256([]byte(repo))
	return hex.EncodeToString(sum[:])
}
