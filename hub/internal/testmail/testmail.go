// Package testmail adapts mailsim to tests.
package testmail

import (
	"testing"

	"github.com/emersion/go-imap/v2"

	"github.com/switchboard-app/switchboard/hub/internal/mailsim"
)

const (
	User     = mailsim.User
	Password = mailsim.Password
)

type Server struct {
	Addr string
	s    *mailsim.Server
	t    *testing.T
}

func Start(t *testing.T) *Server {
	t.Helper()
	s, err := mailsim.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return &Server{Addr: s.Addr, s: s, t: t}
}

func (s *Server) Append(raw []byte) {
	s.t.Helper()
	if err := s.s.Append(raw); err != nil {
		s.t.Fatal(err)
	}
}

func (s *Server) AppendTo(box string, raw []byte) {
	s.t.Helper()
	if err := s.s.AppendTo(box, raw); err != nil {
		s.t.Fatal(err)
	}
}

func (s *Server) AppendFixtures() {
	s.t.Helper()
	if err := s.s.AppendFixtures(); err != nil {
		s.t.Fatal(err)
	}
}

func (s *Server) Flags() map[imap.UID][]imap.Flag {
	s.t.Helper()
	f, err := s.s.Flags()
	if err != nil {
		s.t.Fatal(err)
	}
	return f
}

func (s *Server) Expunge(uid imap.UID) {
	s.t.Helper()
	if err := s.s.Expunge(uid); err != nil {
		s.t.Fatal(err)
	}
}
