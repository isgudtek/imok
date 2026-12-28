package main

import (
	"bufio"
	"context"
	"io"
	"os"
	"strings"
	"sync"

	"golang.org/x/term"

	sdk "imok/pkg/imok"
)

// pendingAsk is one visitor request that waits for the owner's answer in the
// terminal.
type pendingAsk struct {
	ev    sdk.AskEvent
	reply chan askAnswer
}

type askAnswer struct {
	allow  bool
	always bool
}

// approver shows ask events from the SDK in the terminal and turns typed lines
// (y = allow once, a = allow all for the session, n = deny, then Enter) into
// answers.
type approver struct {
	rep   *reporter
	input <-chan string

	mu    sync.Mutex
	queue []pendingAsk
}

func newApprover(rep *reporter, input <-chan string) *approver {
	return &approver{rep: rep, input: input}
}

// startStdin reads lines from stdin when it is a terminal. It returns nil when
// there is no terminal to read from, so the client never blocks on a pipe.
func startStdin(r io.Reader) <-chan string {
	f, ok := r.(*os.File)
	if !ok || !term.IsTerminal(int(f.Fd())) {
		return nil
	}
	ch := make(chan string, 16)
	go func() {
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			ch <- sc.Text()
		}
		close(ch)
	}()
	return ch
}

// head returns the oldest pending ask, without the lock held.
func (a *approver) headLocked() *askMsg {
	if len(a.queue) == 0 {
		return nil
	}
	q := a.queue[0].ev
	return &askMsg{ID: q.ID, Method: q.Method, Path: q.Path, IP: q.IP, Price: q.Price}
}

// ask queues one ask from the SDK and waits for the owner's answer or the end
// of the tunnel.
func (a *approver) ask(ctx context.Context, ev sdk.AskEvent) (allow, always bool) {
	p := pendingAsk{ev: ev, reply: make(chan askAnswer, 1)}
	a.mu.Lock()
	a.queue = append(a.queue, p)
	head := a.headLocked()
	a.mu.Unlock()
	a.rep.SetAsk(head)

	select {
	case ans := <-p.reply:
		return ans.allow, ans.always
	case <-ctx.Done():
		a.done(ev.ID, "cancelled")
		return false, false
	}
}

// done drops an ask the server already resolved (timeout, allow-all, ...) and
// releases its waiter.
func (a *approver) done(id uint64, result string) {
	a.mu.Lock()
	for i, p := range a.queue {
		if p.ev.ID == id {
			a.queue = append(a.queue[:i], a.queue[i+1:]...)
			a.mu.Unlock()
			select {
			case p.reply <- askAnswer{}:
			default:
			}
			a.mu.Lock()
			break
		}
	}
	head := a.headLocked()
	a.mu.Unlock()
	a.rep.SetAsk(head)
}

// run reads owner answers until ctx ends.
func (a *approver) run(ctx context.Context) {
	input := a.input
	for {
		select {
		case <-ctx.Done():
			return
		case line, ok := <-input:
			if !ok {
				input = nil
				continue
			}
			a.answer(line)
		}
	}
}

// answer applies one typed line to the oldest pending ask.
func (a *approver) answer(line string) {
	cmd := strings.ToLower(strings.TrimSpace(line))
	ans := askAnswer{}
	switch cmd {
	case "y", "yes", "allow", "1":
		ans.allow = true
	case "a", "always", "all":
		ans.allow, ans.always = true, true
	case "n", "no", "deny", "0":
	default:
		return
	}
	a.mu.Lock()
	if len(a.queue) == 0 {
		a.mu.Unlock()
		return
	}
	p := a.queue[0]
	a.queue = a.queue[1:]
	if ans.always {
		// Allow-all also covers every other waiting visitor; the server
		// resolves them and sends askDone for each.
		a.queue = nil
	}
	head := a.headLocked()
	a.mu.Unlock()
	select {
	case p.reply <- ans:
	default:
	}
	a.rep.SetAsk(head)
}
