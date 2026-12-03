package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/OmniBBFB/agent-done/internal/remote"
	"github.com/gorilla/websocket"
)

type proxyRequest struct {
	Operation   string
	Session     string
	Interaction string
	Cursor      string
	Limit       int
	Reply       remote.InteractionReply
	Intent      string
	Text        string
	Expires     int64
	Mode        *remote.AutoApproveMode
	Offset      int
}

type proxyResult struct {
	Cards   []remote.Interaction
	History *remote.Page[remote.HistoryItem]
	Status  string
	Problem *remote.Problem
	Mode    remote.AutoApproveMode
	Text    *remote.ApprovalTextPage
}

type proxyCard struct {
	session string
	turn    string
	item    string
	rpc     any
	card    remote.Interaction
	status  string
	text    string
	denial  string
}

type approvalItemKey struct{ session, turn, item string }

type proxyTurn struct {
	session string
	result  chan proxyResult
}

type proxyControl struct {
	mu            sync.Mutex
	observer      *Observer
	upstream      *websocket.Conn
	history       *managedHistory
	cards         map[string]*proxyCard
	byRPC         map[string]*proxyCard
	active        map[string]string
	desktopStarts map[string]string
	phoneStarts   map[string]string
	phoneCalls    map[string]proxyTurn
	approvalItems map[approvalItemKey]map[string]any
}

func newProxyControl(observer *Observer, upstream *websocket.Conn) *proxyControl {
	return &proxyControl{
		observer: observer, upstream: upstream,
		cards: make(map[string]*proxyCard), byRPC: make(map[string]*proxyCard),
		active: make(map[string]string), desktopStarts: make(map[string]string),
		phoneStarts: make(map[string]string), phoneCalls: make(map[string]proxyTurn),
		approvalItems: make(map[approvalItemKey]map[string]any),
	}
}

func proxyControlSocket(connection string) string {
	return filepath.Join(runtimeDir(), "c-"+connection)
}

func validProxyID(value string) bool {
	return len(value) == 32 && strings.IndexFunc(value, func(r rune) bool {
		return !(r >= 'a' && r <= 'f' || r >= '0' && r <= '9')
	}) < 0
}

func (o *Observer) tracks(session string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.sessions[session]
}

// The proxy serializes mode changes and request handling with its writer mutex.
func (o *Observer) approvalMode(session string, mode *remote.AutoApproveMode) remote.AutoApproveMode {
	o.mu.Lock()
	defer o.mu.Unlock()
	if mode != nil {
		if *mode == remote.AutoApproveOff {
			delete(o.autoApprove, session)
		} else {
			o.autoApprove[session] = *mode
		}
	}
	if current, exists := o.autoApprove[session]; exists {
		return current
	}
	return remote.AutoApproveOff
}

func decodeRPC(raw []byte) map[string]any {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var frame map[string]any
	_ = decoder.Decode(&frame)
	return frame
}

func (p *proxyControl) serve(ctx context.Context) (func(), error) {
	socket := proxyControlSocket(p.observer.connection)
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(socket, 0600); err != nil {
		listener.Close()
		return nil, err
	}
	go func() {
		for {
			conn, err := listener.AcceptUnix()
			if err != nil {
				return
			}
			go p.handle(ctx, conn)
		}
	}()
	return func() { listener.Close() }, nil
}

func (p *proxyControl) handle(ctx context.Context, conn *net.UnixConn) {
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	deadline, _ := ctx.Deadline()
	conn.SetDeadline(deadline)
	raw, err := bufio.NewReaderSize(conn, 192<<10).ReadSlice('\n')
	var request proxyRequest
	if err != nil || json.Unmarshal(raw, &request) != nil || request.Session == "" {
		return
	}
	result := p.dispatch(ctx, request)
	_ = json.NewEncoder(conn).Encode(result)
}

func rejected(code string) proxyResult {
	return proxyResult{Problem: &remote.Problem{Code: code}}
}

func (p *proxyControl) dispatch(ctx context.Context, request proxyRequest) proxyResult {
	if request.Operation == "start" {
		return p.start(ctx, request)
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	card := p.cards[request.Interaction]
	if card != nil && card.session != request.Session {
		return rejected("forbidden")
	}
	if request.Operation == "status" && card != nil && card.status != "pending" {
		return proxyResult{Status: card.status}
	}
	if !p.observer.tracks(request.Session) {
		return proxyResult{Status: "expired"}
	}
	switch request.Operation {
	case "history":
		if p.history == nil {
			return proxyResult{}
		}
		return p.history.page(request.Cursor, request.Limit)
	case "auto_approve":
		if ctx.Err() != nil {
			return rejected("unavailable")
		}
		return proxyResult{Mode: p.observer.approvalMode(request.Session, request.Mode)}
	case "list":
		cards := []remote.Interaction{}
		for _, card := range p.cards {
			if card.status == "pending" && card.session == request.Session &&
				(card.card.Expires == 0 || card.card.Expires > time.Now().UnixMilli()) {
				cards = append(cards, card.card)
			}
		}
		return proxyResult{Cards: cards}
	case "status":
		if card == nil {
			return proxyResult{Status: "missing"}
		}
		if card.card.Expires > 0 && card.card.Expires <= time.Now().UnixMilli() {
			return proxyResult{Status: "expired"}
		}
		return proxyResult{Status: card.status}
	case "respond":
		if card == nil {
			return proxyResult{Status: "missing"}
		}
		if card.status != "pending" {
			return proxyResult{Status: card.status}
		}
		if card.card.Expires > 0 && card.card.Expires <= time.Now().UnixMilli() {
			return proxyResult{Status: "expired"}
		}
		if ctx.Err() != nil {
			return rejected("unavailable")
		}
		return p.respond(card, request.Reply)
	case "approval_text":
		if card == nil || card.status != "pending" || card.text == "" {
			return rejected("not_found")
		}
		offset := request.Offset
		if offset < 0 || offset >= len(card.text) || !utf8.RuneStart(card.text[offset]) {
			return rejected("invalid_request")
		}
		text, more := clipText(card.text[offset:], 32<<10)
		page := &remote.ApprovalTextPage{Text: text}
		if more {
			next := offset + len(text)
			page.NextOffset = &next
		}
		return proxyResult{Text: page}
	default:
		return rejected("invalid_request")
	}
}

func (p *proxyControl) respond(card *proxyCard, reply remote.InteractionReply) proxyResult {
	result, problem := codexInteractionResult(card.card, reply, card.denial)
	if problem != nil {
		return proxyResult{Problem: problem}
	}
	return p.submit(card, result)
}

func (p *proxyControl) submit(card *proxyCard, result any) proxyResult {
	frame, err := json.Marshal(map[string]any{"id": card.rpc, "result": result})
	if err != nil {
		return rejected("invalid_request")
	}
	card.status = "unknown"
	card.text = ""
	if err := p.write(frame, websocket.TextMessage); err != nil {
		p.upstream.Close()
		return proxyResult{Status: card.status}
	}
	card.status = "submitted"
	return proxyResult{Status: card.status}
}

func (p *proxyControl) write(raw []byte, frame int) error {
	p.upstream.SetWriteDeadline(time.Now().Add(3 * time.Second))
	err := p.upstream.WriteMessage(frame, raw)
	p.upstream.SetWriteDeadline(time.Time{})
	return err
}

func (p *proxyControl) start(ctx context.Context, request proxyRequest) proxyResult {
	p.mu.Lock()
	session := request.Session
	if !p.observer.tracks(session) {
		p.mu.Unlock()
		return rejected("forbidden")
	}
	if p.sessionBusy(session) || ctx.Err() != nil {
		p.mu.Unlock()
		return rejected("busy")
	}
	if request.Expires <= time.Now().UnixMilli() {
		p.mu.Unlock()
		return proxyResult{Status: "expired"}
	}
	id := p.ownPrefix() + remote.NewID()
	result := make(chan proxyResult, 1)
	p.phoneStarts[session] = id
	p.phoneCalls[id] = proxyTurn{session: session, result: result}
	params := map[string]any{
		"threadId": session, "clientUserMessageId": request.Intent,
		"input": []map[string]string{{"type": "text", "text": request.Text}},
	}
	raw, _ := json.Marshal(map[string]any{"id": id, "method": "turn/start", "params": params})
	err := p.write(raw, websocket.TextMessage)
	p.mu.Unlock()
	if err != nil {
		p.upstream.Close()
		return proxyResult{Status: "unknown"}
	}
	select {
	case outcome := <-result:
		return outcome
	case <-ctx.Done():
		return proxyResult{Status: "unknown"}
	}
}

func (p *proxyControl) ownPrefix() string { return "ad/" + p.observer.connection + "/" }

func (p *proxyControl) sessionBusy(session string) bool {
	if p.active[session] != "" || p.phoneStarts[session] != "" {
		return true
	}
	for _, owner := range p.desktopStarts {
		if owner == session {
			return true
		}
	}
	for _, card := range p.byRPC {
		if card.session == session && (card.status == "pending" || card.status == "submitted") {
			return true
		}
	}
	return false
}

// desktop and start/respond share the same mutex and upstream writer.
func (p *proxyControl) desktop(frame int, raw []byte) ([]byte, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	message := decodeRPC(raw)
	method := str(message["method"])
	if id, ok := message["id"]; ok {
		if method == "" {
			if card := p.byRPC[rpcKey(id)]; card != nil {
				if card.status != "pending" {
					return nil, nil
				}
				card.status = "closed"
				card.text = ""
			}
		} else if method == "turn/start" {
			session := str(object(message["params"])["threadId"])
			if p.phoneStarts[session] != "" {
				result, err := json.Marshal(map[string]any{"id": id, "error": map[string]any{
					"code": -32000, "message": "A phone-originated turn is already starting or running.",
				}})
				return result, err
			}
			p.desktopStarts[rpcKey(id)] = session
		}
	}
	return nil, p.write(p.observer.observe(raw, true), frame)
}

// server returns true only for replies owned by the phone control path.
func (p *proxyControl) server(raw []byte) (owned bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	defer func() {
		if !owned {
			p.observer.observe(raw, false)
		}
	}()
	message := decodeRPC(raw)
	method, params := str(message["method"]), object(message["params"])
	id, hasID := message["id"]
	if method == "" && hasID {
		if key := str(id); strings.HasPrefix(key, p.ownPrefix()) {
			if call, ok := p.phoneCalls[key]; ok {
				delete(p.phoneCalls, key)
				outcome := proxyResult{Status: "unknown"}
				if message["error"] != nil {
					if p.phoneStarts[call.session] == key {
						delete(p.phoneStarts, call.session)
					}
				} else if turn := str(object(object(message["result"])["turn"])["id"]); turn != "" {
					if p.phoneStarts[call.session] == key {
						p.active[call.session] = turn
					}
					outcome.Status = "accepted"
				}
				call.result <- outcome
			}
			return true
		}
		session := p.desktopStarts[rpcKey(id)]
		if session != "" {
			if turn := str(object(object(message["result"])["turn"])["id"]); turn != "" {
				p.active[session] = turn
			}
			delete(p.desktopStarts, rpcKey(id))
		}
		thread := object(object(message["result"])["thread"])
		if sid := str(thread["id"]); sid != "" && str(object(thread["status"])["type"]) == "active" {
			p.active[sid] = "unconfirmed"
		}
		return false
	}
	session := str(params["threadId"])
	if session == "" {
		session = str(params["thread_id"])
	}
	turn := str(params["turnId"])
	if turn == "" {
		turn = str(params["turn_id"])
	}
	switch method {
	case "item/started", "item/completed":
		if p.observer.tracks(session) {
			item := params["item"]
			fields := object(item)
			key := approvalItemKey{session, turn, str(fields["id"])}
			if method == "item/completed" {
				delete(p.approvalItems, key)
			} else if fields["type"] == "fileChange" || fields["type"] == "commandExecution" {
				p.recordApprovalItem(key, fields)
			}
			if p.history != nil && (method == "item/completed" || fields["type"] == "userMessage") {
				if p.history.record(item) && method == "item/started" {
					p.observer.emit(Request{Op: "history_changed", Session: session})
				}
			}
		}
	case "item/fileChange/patchUpdated":
		if p.observer.tracks(session) {
			key := approvalItemKey{session, turn, str(params["itemId"])}
			p.recordApprovalItem(key, map[string]any{"type": "fileChange", "changes": params["changes"]})
		}
	case "turn/started":
		if turn := str(object(params["turn"])["id"]); turn != "" && session != "" {
			p.active[session] = turn
		}
	case "turn/completed":
		turn := str(object(params["turn"])["id"])
		active := p.active[session]
		if active != "" && (active == "unconfirmed" || active == turn) {
			delete(p.active, session)
			delete(p.phoneStarts, session)
		}
		for _, card := range p.byRPC {
			if card.session == session && (card.turn == turn || card.turn == "" && active == turn) {
				card.status = "closed"
				card.text = ""
			}
		}
		p.clearApprovalItems(session, turn)
	case "thread/closed", "thread/archived", "thread/deleted":
		p.finishTurn(session)
	case "serverRequest/resolved":
		if card := p.byRPC[rpcKey(params["requestId"])]; card != nil {
			card.status = "closed"
			card.text = ""
		}
	default:
		if !hasID {
			break
		}
		if p.observer.tracks(session) {
			key := rpcKey(id)
			if card := p.byRPC[key]; card != nil {
				return card.status != "pending"
			}
			itemID := str(params["itemId"])
			item := p.approvalItems[approvalItemKey{session, turn, itemID}]
			if card, ok := codexInteraction(method, params, item, session); ok {
				fullText := approvalSnapshot(&card)
				encoded, err := json.Marshal(card)
				if err == nil && len(encoded) <= 32<<10 {
					pending := &proxyCard{session: session, turn: turn, item: itemID, rpc: id, card: card,
						status: "pending", text: fullText, denial: denialDecision(params)}
					p.cards[card.ID], p.byRPC[key] = pending, pending
					if autoApprovable(method, params, card, p.observer.approvalMode(session, nil)) {
						p.submit(pending, map[string]string{"decision": "accept"})
						return true
					}
					return false
				}
			}
		}
		if p.history != nil {
			// A phone-created session has no TUI to answer unsupported requests.
			reply, _ := json.Marshal(map[string]any{"id": id, "error": map[string]any{
				"code": -32601, "message": "This request is not supported by Agent Done.",
			}})
			if p.write(reply, websocket.TextMessage) != nil {
				p.upstream.Close()
			}
			return true
		}
	}
	return false
}

func (p *proxyControl) recordApprovalItem(key approvalItemKey, item map[string]any) {
	if key.turn == "" || key.item == "" {
		return
	}
	p.approvalItems[key] = item
	if item["type"] != "fileChange" {
		return
	}
	for _, pending := range p.byRPC {
		if pending.session != key.session || pending.turn != key.turn || pending.item != key.item ||
			pending.status != "pending" || pending.card.Details == nil || pending.card.Details.Kind != "file_change" {
			continue
		}
		changes := fileChangeText(item["changes"])
		previous := pending.card.Details.Changes
		if pending.text != "" {
			previous = pending.text
		}
		if changes == previous {
			continue
		}
		// A reply to the previous card must not approve the updated patch.
		delete(p.cards, pending.card.ID)
		pending.card.ID = remote.NewID()
		details := *pending.card.Details
		details.Changes = changes
		details.Preview = ""
		pending.card.Details = &details
		pending.text = approvalSnapshot(&pending.card)
		p.cards[pending.card.ID] = pending
		p.observer.emit(Request{Op: "request_open", Session: key.session, Turn: key.turn, Kind: "approval",
			Connection: p.observer.connection, Key: p.observer.connection + ":" + rpcKey(pending.rpc)})
	}
}

func autoApprovable(method string, params map[string]any, card remote.Interaction, mode remote.AutoApproveMode) bool {
	if mode == remote.AutoApproveOff || !offersApprovalDecision(params, "accept") {
		return false
	}
	switch method {
	case fileApproval:
		return mode == remote.AutoApproveAll
	case commandApproval:
		if !ordinaryCommand(params) {
			return false
		}
		if mode == remote.AutoApproveAll {
			return true
		}
		return card.Details.Kind == "command" && *card.CanApprove && strings.TrimSpace(card.Details.CWD) != ""
	default:
		return false
	}
}

func (p *proxyControl) clearApprovalItems(session, turn string) {
	for key := range p.approvalItems {
		if key.session == session && (turn == "" || key.turn == turn) {
			delete(p.approvalItems, key)
		}
	}
}

func (p *proxyControl) finishTurn(session string) {
	p.clearApprovalItems(session, "")
	delete(p.active, session)
	delete(p.phoneStarts, session)
	for _, card := range p.byRPC {
		if card.session == session {
			card.status = "closed"
			card.text = ""
		}
	}
}

func callProxy(ctx context.Context, connection string, request proxyRequest) (proxyResult, error) {
	if !validProxyID(connection) {
		return proxyResult{}, &remote.Problem{Code: "unavailable"}
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", proxyControlSocket(connection))
	if err != nil {
		return proxyResult{}, &remote.Problem{Code: "unavailable"}
	}
	defer conn.Close()
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(7 * time.Second)
	}
	conn.SetDeadline(deadline)
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	if err := json.NewEncoder(conn).Encode(request); err != nil {
		return proxyResult{}, err
	}
	raw, err := bufio.NewReaderSize(conn, 512<<10).ReadSlice('\n')
	if err != nil {
		return proxyResult{}, err
	}
	var result proxyResult
	if json.Unmarshal(raw, &result) != nil {
		return proxyResult{}, errors.New("invalid proxy reply")
	}
	if result.Problem != nil {
		return result, result.Problem
	}
	return result, nil
}
