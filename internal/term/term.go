// Package term runs a program in a pseudo-terminal sized to part of the dashboard (lazygit in place of the
// chat), keeps its screen in a terminal emulator, and forwards Bubble Tea keys to it.
package term

import (
	"io"
	"os"
	"os/exec"
	"strings"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/vt"
	"github.com/creack/pty"
)

type Term struct {
	emu  *vt.SafeEmulator
	pty  *os.File
	done chan struct{}
}

// Start runs cmd at width×height. changed is called, from another goroutine, whenever the screen changes and
// once cmd has exited.
func Start(cmd *exec.Cmd, width, height int, changed func()) (*Term, error) {
	cmd.Env = append(cmd.Environ(), "TERM=xterm-256color") // what the emulator speaks, whatever the dashboard runs in
	// The pty becomes the program's controlling terminal, so it can open /dev/tty (lazygit does).
	p, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: uint16(width), Rows: uint16(height)})
	if err != nil {
		return nil, err
	}
	t := &Term{emu: vt.NewSafeEmulator(width, height), pty: p, done: make(chan struct{})}
	go func() {
		buf := make([]byte, 32<<10)
		for {
			n, err := p.Read(buf)
			if n > 0 {
				_, _ = t.emu.Write(buf[:n]) // fails only once closed
				changed()
			}
			if err != nil {
				return
			}
		}
	}()
	go func() { _, _ = io.Copy(p, t.emu) }() // keys, and the emulator's answers to the program's queries
	go func() {
		_ = cmd.Wait() // how it exited does not matter: the chat comes back either way
		close(t.done)
		changed()
	}()
	return t, nil
}

// Exited reports whether the program has ended; Close then releases the terminal.
func (t *Term) Exited() bool {
	select {
	case <-t.done:
		return true
	default:
		return false
	}
}

func (t *Term) Close() {
	t.pty.Close()
	t.emu.Close()
}

func (t *Term) Resize(width, height int) {
	_ = pty.Setsize(t.pty, &pty.Winsize{Cols: uint16(width), Rows: uint16(height)}) // fails only once it exited
	t.emu.Resize(width, height)
}

// View is the screen, with the cursor in reverse video where the program shows it.
func (t *Term) View() string {
	lines := strings.Split(t.emu.Render(), "\n")
	if pos := t.emu.CursorPosition(); !t.emu.CursorHidden() && pos.Y >= 0 && pos.Y < len(lines) {
		line := lines[pos.Y]
		line += strings.Repeat(" ", max(0, pos.X+1-ansi.StringWidth(line)))
		under := ansi.Strip(ansi.Cut(line, pos.X, pos.X+1))
		lines[pos.Y] = ansi.Cut(line, 0, pos.X) + "\x1b[7m" + under + "\x1b[m" + ansi.Cut(line, pos.X+1, ansi.StringWidth(line))
	}
	return strings.Join(lines, "\n")
}

// Key forwards a key press to the program.
func (t *Term) Key(msg tea.KeyPressMsg) { t.emu.SendKey(uv.KeyPressEvent(msg)) }

// Paste forwards pasted text, bracketed if the program asked for it.
func (t *Term) Paste(text string) { t.emu.Paste(text) }

// Mouse forwards a mouse event at (x, y), counted from the terminal's top-left corner. The emulator encodes
// it the way the program asked for, and drops it if the program did not turn mouse reporting on.
func (t *Term) Mouse(msg tea.MouseMsg, x, y int) {
	m := uv.Mouse(msg.Mouse())
	m.X, m.Y = x, y
	switch msg.(type) {
	case tea.MouseClickMsg:
		t.emu.SendMouse(uv.MouseClickEvent(m))
	case tea.MouseReleaseMsg:
		t.emu.SendMouse(uv.MouseReleaseEvent(m))
	case tea.MouseWheelMsg:
		t.emu.SendMouse(uv.MouseWheelEvent(m))
	case tea.MouseMotionMsg:
		t.emu.SendMouse(uv.MouseMotionEvent(m))
	}
}
