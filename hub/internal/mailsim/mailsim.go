// Package mailsim runs a real IMAP server in memory: the hub talks to it over
// TCP exactly as it talks to a mail provider. It serves tests and the
// disposable hub used by the Mac screen journey, never a real account.
package mailsim

import (
	"embed"
	"fmt"
	"net"
	"sort"
	"sync"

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
	srv  *imapserver.Server
	wg   sync.WaitGroup
}

// Start serves one account (User/Password) on a free loopback port.
func Start() (*Server, error) {
	mem := imapmemserver.New()
	u := imapmemserver.NewUser(User, Password)
	for _, box := range []string{"INBOX", "Archive"} {
		if err := u.Create(box, nil); err != nil {
			return nil, err
		}
	}
	mem.AddUser(u)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	s := &Server{Addr: ln.Addr().String()}
	s.srv = imapserver.New(&imapserver.Options{
		NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return mem.NewSession(), nil, nil
		},
		InsecureAuth: true,
	})
	s.wg.Add(1)
	go func() { defer s.wg.Done(); s.srv.Serve(ln) }()
	return s, nil
}

func (s *Server) Close() { s.srv.Close(); s.wg.Wait() }

func (s *Server) client() (*imapclient.Client, error) {
	c, err := imapclient.DialInsecure(s.Addr, nil)
	if err != nil {
		return nil, err
	}
	if err := c.Login(User, Password).Wait(); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

// Append stores a raw message in INBOX without any flags.
func (s *Server) Append(raw []byte) error { return s.AppendTo("INBOX", raw) }

// AppendTo stores a raw message in the named mailbox (INBOX or Archive).
func (s *Server) AppendTo(box string, raw []byte) error {
	c, err := s.client()
	if err != nil {
		return err
	}
	defer c.Close()
	cmd := c.Append(box, int64(len(raw)), nil)
	cmd.Write(raw)
	cmd.Close()
	_, err = cmd.Wait()
	return err
}

// Expunge removes one INBOX message by UID, as a mailbox owner deleting mail from another client would.
func (s *Server) Expunge(uid imap.UID) error {
	c, err := s.client()
	if err != nil {
		return err
	}
	defer c.Close()
	if _, err := c.Select("INBOX", nil).Wait(); err != nil {
		return err
	}
	var set imap.UIDSet
	set.AddNum(uid)
	if err := c.Store(set, &imap.StoreFlags{Op: imap.StoreFlagsAdd, Silent: true, Flags: []imap.Flag{imap.FlagDeleted}}, nil).Close(); err != nil {
		return err
	}
	return c.UIDExpunge(set).Close()
}

// AppendFixtures stores every fixture message, in file-name order.
func (s *Server) AppendFixtures() error {
	ents, err := fixtures.ReadDir("testdata")
	if err != nil {
		return err
	}
	names := []string{}
	for _, e := range ents {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	for _, n := range names {
		b, _ := fixtures.ReadFile("testdata/" + n)
		if err := s.Append(b); err != nil {
			return fmt.Errorf("%s: %w", n, err)
		}
	}
	return nil
}

// Flags returns the flags of each INBOX message by UID, to prove a sync left them alone.
func (s *Server) Flags() (map[imap.UID][]imap.Flag, error) {
	c, err := s.client()
	if err != nil {
		return nil, err
	}
	defer c.Close()
	if _, err := c.Select("INBOX", &imap.SelectOptions{ReadOnly: true}).Wait(); err != nil {
		return nil, err
	}
	var all imap.UIDSet
	all.AddRange(1, 0)
	bufs, err := c.Fetch(all, &imap.FetchOptions{UID: true, Flags: true}).Collect()
	if err != nil {
		return nil, err
	}
	out := map[imap.UID][]imap.Flag{}
	for _, b := range bufs {
		out[b.UID] = b.Flags
	}
	return out, nil
}
