package gateway

import (
	"encoding/json"

	"github.com/Altirix/switchboard/internal/jsonrpc"
)

// maxNotices is the most notices that wait for one session. Older ones are dropped.
const maxNotices = 20

// noticePrefix starts each notice in a tool result, so the agent can tell it from the tool's own text.
const noticePrefix = "Switchboard notice: "

// Notify keeps a notice for the session's agent (docs/design.md, section 9.3, step 5). The next tools/call result
// carries it. A GET stream gets it at once, as notifications/message.
func (s *Session) Notify(text string) {
	s.mu.Lock()
	s.notices = append(s.notices, text)
	if len(s.notices) > maxNotices {
		s.notices = s.notices[len(s.notices)-maxNotices:]
	}
	s.mu.Unlock()
	params, _ := json.Marshal(map[string]string{"level": "notice", "logger": "switchboard", "data": text}) // strings only: it cannot fail
	s.fromChild(nil, jsonrpc.NewNotification("notifications/message", params))
}

// NotifySession gives a notice to another live session of the same project. It reports whether that session lives.
func (s *Session) NotifySession(id, text string) bool {
	return s.srv.NotifySession(s.project.Name, id, text)
}

// LiveSession gives a live session of a project, such as for the portal to save its work before it breaks a claim.
func (s *Server) LiveSession(project, id string) (*Session, bool) {
	o := s.session(id)
	if o == nil || o.project.Name != project || o.leaving() {
		return nil, false
	}
	return o, true
}

// NotifySession gives a notice to a live session of a project, such as from the portal. It reports whether that
// session lives.
func (s *Server) NotifySession(project, id, text string) bool {
	o, ok := s.LiveSession(project, id)
	if ok {
		o.Notify(text)
	}
	return ok
}

// withNotices adds the waiting notices to a tools/call result, as text blocks after the tool's own. A reply that is
// an error, or a result without a content list, keeps them waiting.
func (s *Session) withNotices(reply jsonrpc.Message) jsonrpc.Message {
	notes := locked(&s.mu, func() []string { n := s.notices; s.notices = nil; return n })
	if len(notes) == 0 {
		return reply
	}
	var r map[string]json.RawMessage
	var content []json.RawMessage
	if reply.Error != nil || json.Unmarshal(reply.Result, &r) != nil || json.Unmarshal(r["content"], &content) != nil || content == nil {
		s.mu.Lock()
		s.notices = append(notes, s.notices...)
		s.mu.Unlock()
		return reply
	}
	for _, n := range notes {
		b, _ := json.Marshal(map[string]string{"type": "text", "text": noticePrefix + n}) // strings only
		content = append(content, b)
	}
	r["content"], _ = json.Marshal(content) // raw JSON that was just read: it cannot fail
	reply.Result, _ = json.Marshal(r)
	return reply
}
