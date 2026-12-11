//go:build !no_ssh

// SPDX-License-Identifier: AGPL-3.0-or-later

package forum

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
	"unicode"

	tea "charm.land/bubbletea/v2"
	"charm.land/ssh"
	"charm.land/wish/v2"
	"charm.land/wish/v2/bubbletea"
	"github.com/charmbracelet/x/ansi"
	cryptossh "golang.org/x/crypto/ssh"
)

// SSHServer serves the existing account's terminal view. The key file maps
// OpenSSH public keys to account names, with one explicit association per line.
func (a *App) SSHServer(keysFile, hostKey string) (*ssh.Server, error) {
	if keysFile == "" {
		return nil, errors.New("set WITMOOT_SSH_KEYS_FILE to enable SSH")
	}
	if _, err := wishKeys(keysFile); err != nil {
		return nil, err
	}
	opts := []ssh.Option{
		wish.WithPublicKeyAuth(func(ctx ssh.Context, key ssh.PublicKey) bool {
			if !wishKeyAllowed(keysFile, ctx.User(), key) {
				return false
			}
			_, err := a.wishAccount(ctx, ctx.User())
			return err == nil
		}),
		wish.WithIdleTimeout(15 * time.Minute),
		wish.WithMaxTimeout(2 * time.Hour),
		wish.WithMiddleware(bubbletea.Middleware(func(session ssh.Session) (tea.Model, []tea.ProgramOption) {
			pty, _, _ := session.Pty()
			user, _ := a.wishAccount(session.Context(), session.User())
			return wishModel{
				app: a, ctx: session.Context(), width: pty.Window.Width, height: pty.Window.Height, loading: true,
				account: func() (User, error) {
					if !wishKeyAllowed(keysFile, session.User(), session.PublicKey()) {
						return User{}, errors.New("SSH key revoked")
					}
					active, err := a.wishAccount(session.Context(), session.User())
					if err != nil || active.ID != user.ID || user.ID == 0 {
						return User{}, errors.New("account unavailable")
					}
					return active, nil
				},
			}, nil
		}), func(next ssh.Handler) ssh.Handler {
			return func(session ssh.Session) {
				pty, _, ok := session.Pty()
				if session.RawCommand() != "" {
					wish.Fatalln(session, "Open an interactive Witmoot terminal with ssh -t USER@HOST.")
					return
				}
				if !ok || pty.Term == "" || pty.Term == "dumb" {
					// A multiplexed connection can outlive an enrolled key.
					if !wishKeyAllowed(keysFile, session.User(), session.PublicKey()) {
						wish.Fatalln(session, "This SSH key is no longer enrolled.")
						return
					}
					text, err := a.wishSnapshot(session.Context(), session.User())
					if err != nil {
						wish.Fatalln(session, "Could not read this account.")
						return
					}
					_, _ = io.WriteString(session, text)
					return
				}
				next(session)
			}
		}),
	}
	if _, err := os.Lstat(hostKey); err == nil {
		key, err := wishPrivateFile(hostKey)
		if err != nil {
			return nil, err
		}
		opts = append(opts, wish.WithHostKeyPEM(key))
	} else if errors.Is(err, os.ErrNotExist) {
		opts = append(opts, wish.WithHostKeyPath(hostKey))
	} else {
		return nil, err
	}
	return wish.NewServer(opts...)
}

func (a *App) wishAccount(ctx context.Context, name string) (User, error) {
	var user User
	if err := a.store.db.QueryRowContext(ctx, "SELECT id,username,role,timezone FROM users WHERE username=? AND suspended=0 AND deleted=0 AND join_nonce IS NULL", name).Scan(&user.ID, &user.Username, &user.Role, &user.Timezone); err != nil {
		return User{}, err
	}
	mode, err := a.store.Mode(ctx)
	if err != nil || !(requestState{User: &user, Mode: mode}).canRead() {
		return User{}, errors.New("account unavailable in this forum mode")
	}
	return user, nil
}

func wishPrivateFile(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0027 != 0 || info.Size() > 64<<10 {
		return nil, errors.New("SSH files must be private regular files under 64 KiB")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !os.SameFile(info, opened) || opened.Mode().Perm()&0027 != 0 {
		return nil, errors.New("SSH file changed while opening")
	}
	data, err := io.ReadAll(io.LimitReader(f, (64<<10)+1))
	if len(data) > 64<<10 {
		return nil, errors.New("SSH file exceeds its size limit")
	}
	return data, err
}

func wishKeys(path string) (map[string]string, error) {
	raw, err := wishPrivateFile(path)
	if err != nil {
		return nil, err
	}
	keys := make(map[string]string)
	for row, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		split := strings.IndexAny(line, " \t")
		if split < 0 || !usernamePattern.MatchString(line[:split]) {
			return nil, fmt.Errorf("invalid SSH account on line %d", row+1)
		}
		user := line[:split]
		key, _, options, rest, err := cryptossh.ParseAuthorizedKey([]byte(strings.TrimSpace(line[split:])))
		if err != nil || len(options) != 0 || len(rest) != 0 {
			return nil, fmt.Errorf("invalid SSH key on line %d", row+1)
		}
		if _, ok := key.(*cryptossh.Certificate); ok {
			return nil, fmt.Errorf("use a raw SSH public key on line %d", row+1)
		}
		fingerprint := cryptossh.FingerprintSHA256(key)
		if keys[fingerprint] != "" {
			return nil, fmt.Errorf("duplicate SSH key on line %d", row+1)
		}
		keys[fingerprint] = user
	}
	return keys, nil
}

func wishKeyAllowed(file, name string, key ssh.PublicKey) bool {
	if name == "" || key == nil {
		return false
	}
	keys, err := wishKeys(file)
	return err == nil && keys[cryptossh.FingerprintSHA256(key)] == name
}

// Publisher text can contain terminal controls even after HTML sanitizing.
func wishText(value string, multiline bool) string {
	return strings.Map(func(r rune) rune {
		if r == '\n' && multiline {
			return r
		}
		if r == '\n' || r == '\r' || r == '\t' {
			return ' '
		}
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, ansi.Strip(value))
}

func wishTick() tea.Cmd {
	return tea.Tick(10*time.Second, func(time.Time) tea.Msg { return wishCheck{} })
}

type wishCheck struct{}

// wishSnapshot reads the landing view without opening an item or marking it read.
func (a *App) wishSnapshot(ctx context.Context, name string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	user, err := a.wishAccount(ctx, name)
	if err != nil {
		return "", err
	}
	var out strings.Builder

	boards, err := a.store.Boards(ctx, &user)
	if err != nil {
		return "", err
	}
	out.WriteString("Witmoot  /  Boards\n")
	for _, board := range boards {
		name := wishText(board.Name, false)
		if board.Archived {
			name += " (archived)"
		}
		fmt.Fprintf(&out, "%s  [%d threads, %d posts]", name, board.Topics, board.Posts)
		if board.LastTitle != "" {
			fmt.Fprintf(&out, "  %s", wishText(board.LastTitle, false))
		}
		out.WriteByte('\n')
	}
	if len(boards) == 0 {
		out.WriteString("No boards to show.\n")
	}

	return out.String(), nil
}
