// Package testmail runs a real IMAP server in memory for tests: the hub talks
// to it over TCP exactly as it talks to a mail provider.
package testmail

import (
	"embed"
	"net"
	"sort"
	"sync"
	"testing"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
)

//go:embed testdata/*.eml
var fixtures embed.FS

const (
	User     = "sai@example.org"
	Password = "app-password-for-tests"
)

type Server struct {
	Addr string
	t    *testing.T
}

// Start serves one account (User/Password) on a free local port.
func Start(t *testing.T) *Server {
	t.Helper()
	mem := imapmemserver.New()
	u := imapmemserver.NewUser(User, Password)
	if err := u.Create("INBOX", nil); err != nil {
		t.Fatal(err)
	}
	mem.AddUser(u)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := imapserver.New(&imapserver.Options{
		NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return mem.NewSession(), nil, nil
		},
		InsecureAuth: true,
	})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); srv.Serve(ln) }()
	t.Cleanup(func() { srv.Close(); wg.Wait() })
	return &Server{Addr: ln.Addr().String(), t: t}
}

func (s *Server) client() *imapclient.Client {
	c, err := imapclient.DialInsecure(s.Addr, nil)
	if err != nil {
		s.t.Fatal(err)
	}
	if err := c.Login(User, Password).Wait(); err != nil {
		s.t.Fatal(err)
	}
	return c
}

// Append stores a raw message in INBOX without any flags.
func (s *Server) Append(raw []byte) {
	s.t.Helper()
	c := s.client()
	defer c.Close()
	cmd := c.Append("INBOX", int64(len(raw)), nil)
	cmd.Write(raw)
	cmd.Close()
	if _, err := cmd.Wait(); err != nil {
		s.t.Fatal(err)
	}
}

// AppendFixtures stores every fixture message, in file-name order.
func (s *Server) AppendFixtures() {
	s.t.Helper()
	ents, err := fixtures.ReadDir("testdata")
	if err != nil {
		s.t.Fatal(err)
	}
	names := []string{}
	for _, e := range ents {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	for _, n := range names {
		b, _ := fixtures.ReadFile("testdata/" + n)
		s.Append(b)
	}
}

// Flags returns the flags of each INBOX message by UID, to prove a sync left them alone.
func (s *Server) Flags() map[imap.UID][]imap.Flag {
	s.t.Helper()
	c := s.client()
	defer c.Close()
	if _, err := c.Select("INBOX", &imap.SelectOptions{ReadOnly: true}).Wait(); err != nil {
		s.t.Fatal(err)
	}
	var all imap.UIDSet
	all.AddRange(1, 0)
	bufs, err := c.Fetch(all, &imap.FetchOptions{UID: true, Flags: true}).Collect()
	if err != nil {
		s.t.Fatal(err)
	}
	out := map[imap.UID][]imap.Flag{}
	for _, b := range bufs {
		out[b.UID] = b.Flags
	}
	return out
}

// Count returns how many messages INBOX holds.
func (s *Server) Count() int { return len(s.Flags()) }
