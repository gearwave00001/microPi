package coding

import (
	"os"

	"github.com/MichaelKinsy/PiG/internal/codingagent/prompts"
)

// projectSnapshot is the listing of the working folder the prompt carries in its project section (µPi
// agent-session.ts _getProjectSnapshot): none in remote mode.
func (s *Session) projectSnapshot() string {
	if s.noProjectContext {
		return ""
	}
	// µPi: once a session owns a remoteMgr, its live Active() state is authoritative
	// even if PI_REMOTE remains set in the process environment after /remote off.
	remote := os.Getenv("PI_REMOTE") != ""
	if s.remoteMgr != nil {
		remote = s.remoteMgr.Active()
	}
	return prompts.SessionProjectSnapshot(s.services.CWD(), remote)
}
