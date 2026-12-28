package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"os"
	"strings"
	"sync"

	"golang.org/x/term"
)

// approver holds visitor requests that wait for the owner's OK in the
// terminal. The owner types y (allow once), a (allow all for the session) or
// n (deny), then Enter. Lines come from stdin; answers go over the tunnel
// WebSocket.
type approver struct {
	st      *clientState
	rep     *reporter
	input   <-chan string
	resolve chan askDoneMsg

	mu    sync.Mutex
	queue []askMsg
}

func newApprover(st *clientState, rep *reporter, input <-chan string) *approver {
	return &approver{st: st, rep: rep, input: input, resolve: make(chan askDoneMsg, 16)}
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

func (a *approver) head() *askMsg {
	if len(a.queue) == 0 {
		return nil
	}
	q := a.queue[0]
	return &q
}

// add queues one ask from the server and shows it in the terminal.
func (a *approver) add(q askMsg) {
	a.mu.Lock()
	a.queue = append(a.queue, q)
	head := a.head()
	a.mu.Unlock()
	a.rep.SetAsk(head)
}

// remove drops an ask that the server already resolved (for example timeout).
func (a *approver) remove(id uint64) {
	a.mu.Lock()
	for i, q := range a.queue {
		if q.ID == id {
			a.queue = append(a.queue[:i], a.queue[i+1:]...)
			break
		}
	}
	head := a.head()
	a.mu.Unlock()
	a.rep.SetAsk(head)
}

// run reads owner answers and server results until ctx ends.
func (a *approver) run(ctx context.Context) {
	input := a.input
	for {
		select {
		case <-ctx.Done():
			return
		case d := <-a.resolve:
			a.remove(d.ID)
		case line, ok := <-input:
			if !ok {
				input = nil
				continue
			}
			a.answer(line)
		}
	}
}

func (a *approver) answer(line string) {
	cmd := strings.ToLower(strings.TrimSpace(line))
	var allow, always bool
	switch cmd {
	case "y", "yes", "allow", "1":
		allow = true
	case "a", "always", "all":
		allow, always = true, true
	case "n", "no", "deny", "0":
	default:
		return
	}
	a.mu.Lock()
	if len(a.queue) == 0 {
		a.mu.Unlock()
		return
	}
	q := a.queue[0]
	a.queue = a.queue[1:]
	if always {
		// Allow-all also answers every other waiting visitor.
		a.queue = nil
	}
	head := a.head()
	a.mu.Unlock()
	payload, _ := json.Marshal(decisionMsg{ID: q.ID, Allow: allow, Always: always})
	_ = a.st.send(frameDecision, 0, payload)
	a.rep.SetAsk(head)
}

// gotResult feeds a server askDoneMsg into the approver loop.
func (a *approver) gotResult(d askDoneMsg) {
	select {
	case a.resolve <- d:
	default:
	}
}
