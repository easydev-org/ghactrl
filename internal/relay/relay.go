// Command ghactrl-server is the relay. It has TWO jobs, deliberately separate:
//
//  1. CONTROL: a DUMB byte pump. An agent and an operator each open a WebSocket for the same jobname
//     and the relay forwards every binary message from one to the other VERBATIM, both ways. It never
//     parses or injects a control frame: the control protocol is agentkit's, spoken END-TO-END by the
//     client (operator) and the server (agent). So the relay cannot fall out of sync with the
//     protocol, and a new op (file*, script, env, ...) needs NO relay change.
//
//  2. PROXY: a relay-side HTTP bridge. A public request to <jobname>.<domain> is answered by a service
//     inside the runner. The relay forwards it down a SEPARATE `role=proxy` WebSocket as one Http
//     frame and waits for the matching HttpResp — because the relay terminates the public TLS/HTTP and
//     must speak HTTP to the agent's service on the caller's behalf.
//
// = THE IDENTITY/ADMISSION SURFACE =====================================================
//
//	/register   a display USER {name, email, avatar}. No auth in phase one.
//	/secret     for one DISPATCH: {jobname, user} -> a one-time SECRET (~10 min, single use). The
//	            jobname must be unused: a repeat is refused (must pick another).
//	/info       -> {addr}: the public wss:// a runner should dial.
//	/ident      -> {who, email, avatar}: the identity registered for a jobname's dispatch.
//	/ws?role=runner&jobname=J&secret=S          the agent (control). Secret-auth.
//	/ws?role=operator&jobname=J  + Bearer key    the operator (control). Fixed CLI key. Byte-pumped.
//	/ws?role=proxy&jobname=J&secret=S            the agent's HTTP bridge for <jobname>.<domain>.
//
// The SECRET is put into the workflow dispatch inputs (PUBLIC on the run page), so it is single-use
// (the first agent consumes it), short-lived, and carries no authority beyond "be the agent for this
// jobname". A tiny race window is accepted - phase one has no OIDC.
package relay

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/easydev-org/agentkit/client"
	"github.com/easydev-org/agentkit/ws"
	"google.golang.org/protobuf/proto"

	pb "github.com/easydev-org/ghactrl/protocol/gen"
)

// ---- users + secrets --------------------------------------------------------------------

type user struct{ Name, Email, Avatar string }

type secretState struct {
	user     string
	expires  time.Time
	consumed string // the agent instance that consumed it ("" = not yet). The same inst may reconnect.
}

type store struct {
	mu      sync.Mutex
	users   map[string]user // name -> user
	secrets map[string]*secretState
	jobs    map[string]bool   // jobnames that have been dispatched (uniqueness)
	jobUser map[string]string // jobname -> the registered display name (for /ident)
}

func newStore() *store {
	return &store{users: map[string]user{}, secrets: map[string]*secretState{},
		jobs: map[string]bool{}, jobUser: map[string]string{}}
}

func randHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

func (st *store) register(name, email, avatar string) user {
	u := user{Name: name, Email: email, Avatar: avatar}
	st.mu.Lock()
	st.users[name] = u
	st.mu.Unlock()
	return u
}

// newSecret reserves the jobname and mints a one-time secret. ok is false if the jobname is taken.
func (st *store) newSecret(jobname, username string, ttl time.Duration) (secret string, exp time.Time, ok bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.jobs[jobname] {
		return "", time.Time{}, false
	}
	st.jobs[jobname] = true
	st.jobUser[jobname] = username
	secret = randHex(24)
	exp = time.Now().Add(ttl)
	st.secrets[secret] = &secretState{user: username, expires: exp}
	return secret, exp, true
}

// consume checks a secret for a runner or proxy. The first agent consumes it; the same inst may
// reconnect; a different agent is refused.
func (st *store) consume(secret, inst string) (username string, ok bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	s := st.secrets[secret]
	if s == nil || time.Now().After(s.expires) {
		return "", false
	}
	if s.consumed == "" {
		s.consumed = inst
		return s.user, true
	}
	if s.consumed == inst {
		return s.user, true
	}
	return "", false
}

func (st *store) identityFor(jobname string) (user, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	name, ok := st.jobUser[jobname]
	if !ok {
		return user{}, false
	}
	// The jobname is known once dispatched; the display identity may not be registered yet, in which
	// case it is simply empty (the agent then keeps its own git config).
	u := st.users[name]
	return u, true
}

// ---- websocket plumbing -----------------------------------------------------------------
//
// peer is one WebSocket with a single writer goroutine, so the two directions never interleave a
// partial write on the socket.
//
// TWO delivery policies, and the distinction matters for the operator channel:
//
//   - RELIABLE (operators): NEVER drop a frame because of a momentary write stall. A 100ms poll
//     stream produces ~6600 frames over an 11-minute job; the old "drop when the 256-slot buffer is
//     full" rule disconnected the operator control channel the instant a single Cloudflare write
//     hiccuped, which is exactly what made long jobs fail on an exit-0 build. A reliable peer gets a
//     big buffer and, if that also fills, applies BACKPRESSURE (blocks the sender up to 60s) so the
//     agent's reply stream pauses briefly instead of the control channel dying. It is only torn down
//     after a full minute of the reader not draining anything - a truly dead peer.
//
//   - BEST-EFFORT (agent/proxy data): drop-and-close when full. That is still the right failure for a
//     bulk data bridge, where a stuck peer must not stall everything behind it.

type peer struct {
	conn     *websocket.Conn
	send     chan []byte
	done     chan struct{}
	once     sync.Once
	reliable bool
}

func newPeer(conn *websocket.Conn, cap int, reliable bool) *peer {
	return &peer{conn: conn, send: make(chan []byte, cap), done: make(chan struct{}), reliable: reliable}
}

func (p *peer) close() { p.once.Do(func() { close(p.done); _ = p.conn.Close() }) }

func (p *peer) writePump() {
	ping := time.NewTicker(20 * time.Second)
	defer func() { ping.Stop(); p.close() }()
	for {
		select {
		case <-p.done:
			_ = p.conn.WriteMessage(websocket.CloseMessage,
				websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""))
			return
		case msg := <-p.send:
			// 60s, not 20s: with many operators/jobs multiplexed through one Cloudflare tunnel a
			// single write can stall far longer than 20s under load; a 20s deadline closed the
			// control channel and forced a reconnect mid-job. The reliable path already bounds a
			// genuinely dead peer via enqueue's own stall timeout.
			_ = p.conn.SetWriteDeadline(time.Now().Add(60 * time.Second))
			if err := p.conn.WriteMessage(websocket.BinaryMessage, msg); err != nil {
				return
			}
		case <-ping.C:
			_ = p.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if err := p.conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		}
	}
}

func (p *peer) enqueue(b []byte) {
	// Never send on a dead peer (avoids the send-on-closed-channel panic the old design risked).
	select {
	case <-p.done:
		return
	default:
	}
	if p.reliable {
		// Backpressure, not drop: block up to 60s for room, then give up on a truly stuck peer.
		select {
		case p.send <- b:
		case <-p.done:
		case <-time.After(60 * time.Second):
			log.Printf("relay: reliable peer stalled for 60s; closing")
			p.close()
		}
		return
	}
	select {
	case p.send <- b:
	default:
		p.close()
	}
}
func (p *peer) sendFrame(f *pb.Frame) {
	if b, err := proto.Marshal(f); err == nil {
		p.enqueue(b)
	}
}

// job is one jobname's session: at most one agent, one operator (control) and one proxy bridge, plus
// in-flight proxy requests.
type job struct {
	mu        sync.Mutex
	agent     *peer // control channel to the agent
	agentID   string
	operators map[*peer]struct{} // control channels to operators (>=1; several may watch/drive)
	proxy     *peer              // the agent's HTTP bridge
	proxyAck  map[string]chan *pb.ProxyAck
	label     string // the runner's own label (e.g. its OS), reported at connect
	who       string
	email     string
	avatar    string
	pending   map[string]chan *pb.HttpResp
	// state is the runner's lifecycle as recorded by the relay registry:
	//   "running" (default: an agent is attached and a task may be running)
	//   "idle"    (agent attached but NO task is running - a debug-held or sandbox runner the
	//              user may drive, or a debug=true runner whose task FAILED and was kept alive)
	// There is no "stopped" entry here: a disconnected agent is removed from the registry entirely.
	state string
}

func (j *job) addOperator(p *peer) {
	j.mu.Lock()
	if j.operators == nil {
		j.operators = map[*peer]struct{}{}
	}
	j.operators[p] = struct{}{}
	j.mu.Unlock()
}
func (j *job) delOperator(p *peer) {
	j.mu.Lock()
	delete(j.operators, p)
	n := len(j.operators)
	j.mu.Unlock()
	_ = n
}
func (j *job) broadcast(b []byte) {
	j.mu.Lock()
	ops := make([]*peer, 0, len(j.operators))
	for p := range j.operators {
		ops = append(ops, p)
	}
	j.mu.Unlock()
	for _, p := range ops {
		p.enqueue(b)
	}
}

func (j *job) deliver(id string, r *pb.HttpResp) {
	j.mu.Lock()
	ch := j.pending[id]
	j.mu.Unlock()
	if ch != nil {
		select {
		case ch <- r:
		default:
		}
	}
}

type relay struct {
	st       *store
	opKey    string
	addr     string
	ttl      time.Duration
	mu       sync.Mutex
	jobs     map[string]*job
	connMu   sync.Mutex
	connAll  int
	connIP   map[string]int
	maxAll   int
	maxPerIP int
	reqSeq   uint64

	// leases: a jobname -> last time an orchestrator said "I am still driving this". A janitor expires
	// stale ones (orchd died, SIGKILLed with its job) and tells the agent to stop, so cancelling the
	// orchestrator reliably stops its children even across a shared (external) relay.
	leaseMu  sync.Mutex
	leases   map[string]time.Time
	leaseTTL time.Duration
}

func (r *relay) admit(ip string) string {
	r.connMu.Lock()
	defer r.connMu.Unlock()
	if r.maxAll > 0 && r.connAll >= r.maxAll {
		return "global connection limit"
	}
	if r.maxPerIP > 0 && r.connIP[ip] >= r.maxPerIP {
		return "too many connections from this address"
	}
	r.connAll++
	r.connIP[ip]++
	return ""
}
func (r *relay) release(ip string) {
	r.connMu.Lock()
	r.connAll--
	if r.connIP[ip] <= 1 {
		delete(r.connIP, ip)
	} else {
		r.connIP[ip]--
	}
	r.connMu.Unlock()
}
func (r *relay) job(name string) *job {
	r.mu.Lock()
	defer r.mu.Unlock()
	j := r.jobs[name]
	if j == nil {
		j = &job{pending: map[string]chan *pb.HttpResp{}, proxyAck: map[string]chan *pb.ProxyAck{}, operators: map[*peer]struct{}{}, state: "running"}
		r.jobs[name] = j
	}
	return j
}
func (r *relay) nextReqID() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reqSeq++
	return fmt.Sprintf("%d", r.reqSeq)
}

var upgrader = websocket.Upgrader{
	ReadBufferSize: 64 * 1024, WriteBufferSize: 64 * 1024,
	CheckOrigin: func(*http.Request) bool { return true },
}

func (r *relay) opAuthorized(req *http.Request) bool {
	if r.opKey == "" {
		return true
	}
	got := ""
	if h := req.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		got = strings.TrimPrefix(h, "Bearer ")
	}
	// also accept ?key= / ?token= (browsers' EventSource cannot set headers; the dashboard uses these)
	if got == "" {
		got = req.URL.Query().Get("key")
	}
	if got == "" {
		got = req.URL.Query().Get("token")
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(r.opKey)) == 1
}

func (r *relay) handleWS(w http.ResponseWriter, req *http.Request) {
	role := req.URL.Query().Get("role")
	name := req.URL.Query().Get("jobname")
	if name == "" {
		http.Error(w, "jobname is required", http.StatusBadRequest)
		return
	}
	ip := clientIP(req)
	if reason := r.admit(ip); reason != "" {
		http.Error(w, reason, http.StatusTooManyRequests)
		return
	}
	switch role {
	case "runner":
		inst := req.URL.Query().Get("inst")
		username, ok := r.st.consume(req.URL.Query().Get("secret"), inst)
		if !ok {
			r.release(ip)
			http.Error(w, "bad, expired, or already-used secret", http.StatusUnauthorized)
			return
		}
		r.serveAgent(w, req, name, inst, username, ip)
	case "proxy":
		// Two callers share this role:
		//   - the AGENT's HTTP bridge, authenticated by its one-time secret (the same process);
		//   - an OPERATOR changing the proxy target at runtime, authenticated by the operator key.
		// The relay knows SetProxy/ProxyAck here because it owns the public HTTP side; the agentkit
		// control channel stays a pure byte pump.
		if r.opAuthorized(req) {
			r.serveProxyOperator(w, req, name, ip)
			return
		}
		inst := req.URL.Query().Get("inst")
		if _, ok := r.st.consume(req.URL.Query().Get("secret"), inst); !ok {
			r.release(ip)
			http.Error(w, "bad, expired, or already-used secret", http.StatusUnauthorized)
			return
		}
		r.serveProxy(w, req, name, ip)
	case "operator":
		if !r.opAuthorized(req) {
			r.release(ip)
			http.Error(w, "operator key required", http.StatusUnauthorized)
			return
		}
		r.serveOperator(w, req, name, ip)
	default:
		r.release(ip)
		http.Error(w, "role must be runner, operator or proxy", http.StatusBadRequest)
	}
}

// serveAgent attaches the runner's control WebSocket to its job and pumps messages BOTH ways. It does
// NOT parse or inject: the payload is agentkit's, spoken end-to-end by the operator.
func (r *relay) serveAgent(w http.ResponseWriter, req *http.Request, name, inst, username, ip string) {
	conn, err := upgrader.Upgrade(w, req, nil)
	if err != nil {
		r.release(ip)
		log.Printf("upgrade agent %q: %v", name, err)
		return
	}
	defer r.release(ip)

	// The agent control channel carries the operator's job-poll requests; dropping it also kills a
	// running job, so it is RELIABLE too (backpressure, not drop).
	p := newPeer(conn, 8192, true)
	go p.writePump()

	j := r.job(name)
	j.mu.Lock()
	if j.agent != nil && (inst == "" || j.agentID != inst) {
		j.mu.Unlock()
		p.close()
		return
	}
	if j.agent != nil {
		j.agent.close()
	}
	j.agent, j.agentID = p, inst
	j.label = req.URL.Query().Get("label")
	j.mu.Unlock()
	log.Printf("agent control joined job %q (user %q)", name, username)

	defer func() {
		j.mu.Lock()
		if j.agent == p {
			j.agent = nil
			j.agentID = ""
			j.label = ""
		}
		empty := j.agent == nil && len(j.operators) == 0 && j.proxy == nil
		j.mu.Unlock()
		p.close()
		r.dropJobIfEmpty(name, j, empty)
		log.Printf("agent control left job %q", name)
	}()

	for {
		_, msg, err := conn.ReadMessage()
		if err != nil {
			return
		}
		// VERBATIM: forward the agent's control bytes to EVERY operator untouched (several may watch).
		j.broadcast(msg)
	}
}

// serveOperator attaches the operator's control WebSocket and forwards its bytes to the agent VERBATIM.
func (r *relay) serveOperator(w http.ResponseWriter, req *http.Request, name, ip string) {
	conn, err := upgrader.Upgrade(w, req, nil)
	if err != nil {
		r.release(ip)
		log.Printf("upgrade operator %q: %v", name, err)
		return
	}
	defer r.release(ip)

	// RELIABLE, large buffer (see peer doc): the operator carries a 100ms job-poll stream, so it must
	// not be dropped on a momentary write stall. 8192 frames ≈ 13 minutes of polling headroom.
	p := newPeer(conn, 8192, true)
	go p.writePump()

	j := r.job(name)
	j.addOperator(p)
	log.Printf("operator joined job %q", name)

	defer func() {
		j.delOperator(p)
		j.mu.Lock()
		empty := j.agent == nil && len(j.operators) == 0 && j.proxy == nil
		j.mu.Unlock()
		p.close()
		r.dropJobIfEmpty(name, j, empty)
		log.Printf("operator left job %q", name)
	}()

	for {
		_, msg, err := conn.ReadMessage()
		if err != nil {
			return
		}
		j.mu.Lock()
		ag := j.agent
		j.mu.Unlock()
		if ag != nil {
			ag.enqueue(msg)
		}
	}
}

// serveProxy attaches the agent's HTTP bridge: the relay sends Http frames and reads HttpResp frames.
func (r *relay) serveProxy(w http.ResponseWriter, req *http.Request, name, ip string) {
	conn, err := upgrader.Upgrade(w, req, nil)
	if err != nil {
		r.release(ip)
		log.Printf("upgrade proxy %q: %v", name, err)
		return
	}
	defer r.release(ip)

	p := newPeer(conn, 256, false) // bulk HTTP bridge: drop a stalled peer rather than stall the relay
	go p.writePump()

	j := r.job(name)
	j.mu.Lock()
	if j.proxy != nil {
		j.proxy.close()
	}
	j.proxy = p
	j.mu.Unlock()
	log.Printf("agent proxy joined job %q", name)

	defer func() {
		j.mu.Lock()
		if j.proxy == p {
			j.proxy = nil
		}
		empty := j.agent == nil && len(j.operators) == 0 && j.proxy == nil
		j.mu.Unlock()
		p.close()
		r.dropJobIfEmpty(name, j, empty)
		log.Printf("agent proxy left job %q", name)
	}()

	for {
		_, msg, err := conn.ReadMessage()
		if err != nil {
			return
		}
		var f pb.Frame
		if proto.Unmarshal(msg, &f) != nil {
			continue
		}
		if resp := f.GetHttpresp(); resp != nil {
			j.deliver(resp.Id, resp)
			continue
		}
		if ack := f.GetAck(); ack != nil {
			j.mu.Lock()
			for id, ch := range j.proxyAck {
				select {
				case ch <- ack:
				default:
				}
				delete(j.proxyAck, id)
			}
			j.mu.Unlock()
		}
	}
}

// serveProxyOperator lets an operator change the live proxy target: its SetProxy frames are forwarded
// to the agent's proxy bridge, and the bridge's ProxyAck is relayed back to this connection.
func (r *relay) serveProxyOperator(w http.ResponseWriter, req *http.Request, name, ip string) {
	conn, err := upgrader.Upgrade(w, req, nil)
	if err != nil {
		r.release(ip)
		log.Printf("upgrade proxy-op %q: %v", name, err)
		return
	}
	defer r.release(ip)
	p := newPeer(conn, 64, true) // operator proxy-target channel: low volume, keep it reliable
	go p.writePump()
	defer p.close()

	j := r.job(name)
	for {
		_, msg, err := conn.ReadMessage()
		if err != nil {
			return
		}
		var f pb.Frame
		if proto.Unmarshal(msg, &f) != nil {
			continue
		}
		sp := f.GetSetproxy()
		if sp == nil {
			continue
		}
		j.mu.Lock()
		ag := j.proxy
		j.mu.Unlock()
		if ag == nil {
			p.sendFrame(&pb.Frame{Payload: &pb.Frame_Ack{Ack: &pb.ProxyAck{Error: "no proxy bridge for " + name}}})
			continue
		}
		// Forward SetProxy to the bridge and wait for its ProxyAck (delivered via the bridge reader).
		ch := make(chan *pb.ProxyAck, 1)
		j.mu.Lock()
		if j.proxyAck == nil {
			j.proxyAck = map[string]chan *pb.ProxyAck{}
		}
		ackID := r.nextReqID()
		j.proxyAck[ackID] = ch
		j.mu.Unlock()
		ag.sendFrame(&pb.Frame{Payload: &pb.Frame_Setproxy{Setproxy: &pb.SetProxy{Target: sp.Target}}})
		select {
		case ack := <-ch:
			p.sendFrame(&pb.Frame{Payload: &pb.Frame_Ack{Ack: ack}})
		case <-time.After(15 * time.Second):
			p.sendFrame(&pb.Frame{Payload: &pb.Frame_Ack{Ack: &pb.ProxyAck{Error: "agent did not acknowledge"}}})
		}
		j.mu.Lock()
		delete(j.proxyAck, ackID)
		j.mu.Unlock()
	}
}

func (r *relay) dropJobIfEmpty(name string, j *job, empty bool) {
	if !empty {
		return
	}
	r.mu.Lock()
	if r.jobs[name] == j {
		delete(r.jobs, name)
	}
	r.mu.Unlock()
}

// proxyHandler serves public HTTP for <jobname>.<domain>: it forwards the request down the job's proxy
// bridge as one Http frame and returns the matching HttpResp.
//
//go:embed ui.html
var uiHTML []byte

func (r *relay) handleUI(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(uiHTML)
}

// rootHandler serves the dashboard for the CONTROL host (the relay itself / a quick-tunnel domain),
// and proxies everything else to <jobname>.<visitor-domain>. A request is "control" when its first
// host label is not a live job.
func (r *relay) rootHandler(w http.ResponseWriter, req *http.Request) {
	// explicit UI paths on any host
	if req.URL.Path == "/ui" || req.URL.Path == "/ui/" {
		r.handleUI(w, req)
		return
	}
	name := jobFromRequest(req)
	r.mu.Lock()
	j := r.jobs[name]
	r.mu.Unlock()
	if j == nil && req.URL.Path == "/" {
		// control host landing page
		r.handleUI(w, req)
		return
	}
	r.proxyHandler(w, req)
}

func (r *relay) proxyHandler(w http.ResponseWriter, req *http.Request) {
	name := jobFromRequest(req)
	r.mu.Lock()
	j := r.jobs[name]
	r.mu.Unlock()
	var ag *peer
	if j != nil {
		j.mu.Lock()
		ag = j.proxy
		j.mu.Unlock()
	}
	if ag == nil {
		http.Error(w, "no agent for "+name, http.StatusBadGateway)
		return
	}

	body, _ := io.ReadAll(io.LimitReader(req.Body, 32<<20))
	hdrs := map[string]string{}
	for k, v := range req.Header {
		switch strings.ToLower(k) {
		case "connection", "upgrade", "proxy-connection", "keep-alive", "transfer-encoding", "te", "trailer", "host":
			continue
		}
		hdrs[k] = strings.Join(v, ", ")
	}
	id := r.nextReqID()
	ch := make(chan *pb.HttpResp, 1)
	j.mu.Lock()
	j.pending[id] = ch
	j.mu.Unlock()
	ag.sendFrame(&pb.Frame{Payload: &pb.Frame_Http{Http: &pb.Http{
		Id: id, Method: req.Method, Path: req.URL.RequestURI(), Headers: hdrs, Body: body}}})
	select {
	case resp := <-ch:
		for k, v := range resp.Headers {
			w.Header().Set(k, v)
		}
		st := int(resp.Status)
		if st == 0 {
			st = 200
		}
		w.WriteHeader(st)
		w.Write(resp.Body)
	case <-time.After(60 * time.Second):
		http.Error(w, "agent did not answer within 60s", http.StatusGatewayTimeout)
	}
	j.mu.Lock()
	delete(j.pending, id)
	j.mu.Unlock()
}

func jobFromRequest(req *http.Request) string {
	if n := req.URL.Query().Get("jobname"); n != "" {
		return n
	}
	if n := req.Header.Get("X-Jobname"); n != "" {
		return n
	}
	host := req.Host
	if i := strings.IndexByte(host, '.'); i > 0 {
		return host[:i]
	}
	return host
}

func clientIP(req *http.Request) string {
	if ip := req.Header.Get("CF-Connecting-IP"); ip != "" {
		return ip
	}
	host, _, _ := net.SplitHostPort(req.RemoteAddr)
	return host
}

// ---- REST -------------------------------------------------------------------------------

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func (r *relay) handleRegister(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	var in struct{ Name, Email, Avatar string }
	if err := json.NewDecoder(io.LimitReader(req.Body, 1<<16)).Decode(&in); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	if in.Name == "" {
		http.Error(w, "name is required", http.StatusBadRequest)
		return
	}
	u := r.st.register(in.Name, in.Email, in.Avatar)
	writeJSON(w, 200, map[string]any{"user": u})
}

func (r *relay) handleSecret(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	if !r.opAuthorized(req) {
		http.Error(w, "operator key required", http.StatusUnauthorized)
		return
	}
	var in struct{ Jobname, User string }
	if err := json.NewDecoder(io.LimitReader(req.Body, 1<<16)).Decode(&in); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	if in.Jobname == "" || in.User == "" {
		http.Error(w, "jobname and user are required", http.StatusBadRequest)
		return
	}
	secret, exp, ok := r.st.newSecret(in.Jobname, in.User, r.ttl)
	if !ok {
		http.Error(w, "jobname already used; pick another", http.StatusConflict)
		return
	}
	writeJSON(w, 200, map[string]any{"secret": secret, "expires": exp.Unix()})
}

func (rl *Relay) handleLease(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	if !rl.opAuthorized(req) {
		http.Error(w, "operator key required", http.StatusUnauthorized)
		return
	}
	var in struct {
		Jobnames []string `json:"jobnames"`
	}
	if err := json.NewDecoder(io.LimitReader(req.Body, 1<<20)).Decode(&in); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	rl.Lease(in.Jobnames)
	writeJSON(w, 200, map[string]any{"leased": len(in.Jobnames)})
}

// probeDial opens a READ-ONLY operator websocket to this relay for the given job, using the request's
// own host so it works whether called on loopback or the public URL. It is used by /probe/*.
func (r *relay) probeDial(req *http.Request, job string) (*client.Client, *websocket.Conn, error) {
	scheme := "ws"
	if req.TLS != nil || req.Header.Get("X-Forwarded-Proto") == "https" {
		scheme = "wss"
	}
	u := fmt.Sprintf("%s://%s/ws?role=operator&jobname=%s", scheme, req.Host, job)
	h := http.Header{}
	if r.opKey != "" {
		h.Set("Authorization", "Bearer "+r.opKey)
	}
	c, _, err := websocket.DefaultDialer.Dial(u, h)
	if err != nil {
		return nil, nil, err
	}
	c.SetReadLimit(32 << 20)
	return client.New(ws.New(c), ""), c, nil
}

// /probe/jobs?jobname=J  ->  the list of jobs on that runner (metadata), read over the agent.
func (rl *Relay) handleProbeJobs(w http.ResponseWriter, req *http.Request) {
	if !rl.opAuthorized(req) {
		http.Error(w, "operator key required", http.StatusUnauthorized)
		return
	}
	name := req.URL.Query().Get("jobname")
	if name == "" {
		http.Error(w, "jobname required", http.StatusBadRequest)
		return
	}
	cl, raw, err := rl.probeDial(req, name)
	if err != nil {
		http.Error(w, "connect: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer raw.Close()
	defer cl.Close()
	ctx, cancel := context.WithTimeout(req.Context(), 15*time.Second)
	defer cancel()
	jobs, err := cl.Jobs(ctx)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	writeJSON(w, 200, map[string]any{"jobname": name, "jobs": jobs})
}

// /probe/workflow?prefix=P  ->  the progress of ONE orch run across ALL its child runners: every online
// agent whose jobname starts with P, and for each, its job list (metadata: name/state/exit). This is the
// "watch the whole workflow" API the CLI polls - it aggregates the per-runner /probe/jobs in one reply.
func (rl *Relay) handleProbeWorkflow(w http.ResponseWriter, req *http.Request) {
	if !rl.opAuthorized(req) {
		http.Error(w, "operator key required", http.StatusUnauthorized)
		return
	}
	prefix := req.URL.Query().Get("prefix")
	if prefix == "" {
		http.Error(w, "prefix required", http.StatusBadRequest)
		return
	}
	// collect the online jobnames matching the prefix
	type runnerJobs struct {
		Jobname string   `json:"jobname"`
		Label   string   `json:"label"`
		Jobs    []string `json:"jobs"` // "id state exit command"
		Err     string   `json:"error,omitempty"`
	}
	rl.mu.Lock()
	var names []string
	labels := map[string]string{}
	for name, j := range rl.jobs {
		if strings.HasPrefix(name, prefix) {
			j.mu.Lock()
			if j.agent != nil {
				names = append(names, name)
				labels[name] = j.label
			}
			j.mu.Unlock()
		}
	}
	rl.mu.Unlock()
	sort.Strings(names)

	out := make([]runnerJobs, len(names))
	var wg sync.WaitGroup
	for i, name := range names {
		wg.Add(1)
		go func(i int, name string) {
			defer wg.Done()
			rj := runnerJobs{Jobname: name, Label: labels[name]}
			cl, raw, err := rl.probeDial(req, name)
			if err != nil {
				rj.Err = err.Error()
				out[i] = rj
				return
			}
			defer raw.Close()
			defer cl.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
			defer cancel()
			jobs, err := cl.Jobs(ctx)
			if err != nil {
				rj.Err = err.Error()
				out[i] = rj
				return
			}
			for _, jb := range jobs {
				rj.Jobs = append(rj.Jobs, fmt.Sprintf("%s\t%s\texit=%d\t%s",
					jb.GetJobId(), jb.GetState(), jb.GetExit(), firstLineOf(jb.GetCommand())))
			}
			out[i] = rj
		}(i, name)
	}
	wg.Wait()
	writeJSON(w, 200, map[string]any{"prefix": prefix, "runners": out})
}

func firstLineOf(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// /probe/job?jobname=J&id=I&since=N  ->  one job's state and output from byte `since` (tail it by
// advancing since). This is the "see a running step live" API: the agent writes output to a file and
// serves it by offset, so you read it WHILE the job runs - unlike GitHub Actions' step logs.
func (rl *Relay) handleProbeJob(w http.ResponseWriter, req *http.Request) {
	if !rl.opAuthorized(req) {
		http.Error(w, "operator key required", http.StatusUnauthorized)
		return
	}
	name := req.URL.Query().Get("jobname")
	id := req.URL.Query().Get("id")
	since := int64(0)
	if v := req.URL.Query().Get("since"); v != "" {
		fmt.Sscanf(v, "%d", &since)
	}
	if name == "" || id == "" {
		http.Error(w, "jobname and id required", http.StatusBadRequest)
		return
	}
	cl, raw, err := rl.probeDial(req, name)
	if err != nil {
		http.Error(w, "connect: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer raw.Close()
	defer cl.Close()
	ctx, cancel := context.WithTimeout(req.Context(), 15*time.Second)
	defer cancel()
	ji, err := cl.Job(ctx, id, since, false)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	writeJSON(w, 200, ji)
}

// /probe/follow?jobname=J&id=I  ->  Server-Sent Events: streams a running job's new output as it grows,
// then a final event with the exit code. `curl -N` it to watch a step live.
func (rl *Relay) handleProbeFollow(w http.ResponseWriter, req *http.Request) {
	if !rl.opAuthorized(req) {
		http.Error(w, "operator key required", http.StatusUnauthorized)
		return
	}
	name, id := req.URL.Query().Get("jobname"), req.URL.Query().Get("id")
	if name == "" || id == "" {
		http.Error(w, "jobname and id required", http.StatusBadRequest)
		return
	}
	fl, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	fl.Flush()

	cl, raw, err := rl.probeDial(req, name)
	if err != nil {
		fmt.Fprintf(w, "event: error\ndata: %s\n\n", err.Error())
		fl.Flush()
		return
	}
	defer raw.Close()
	defer cl.Close()

	var since int64
	for {
		select {
		case <-req.Context().Done():
			return
		default:
		}
		ctx, cancel := context.WithTimeout(req.Context(), 15*time.Second)
		ji, err := cl.Job(ctx, id, since, false)
		cancel()
		if err != nil {
			fmt.Fprintf(w, "event: error\ndata: %s\n\n", err.Error())
			fl.Flush()
			return
		}
		if ji.Output != "" {
			since += int64(len(ji.Output))
			b, _ := json.Marshal(map[string]any{"output": ji.Output, "state": ji.State, "since": since})
			fmt.Fprintf(w, "data: %s\n\n", b)
			fl.Flush()
		}
		if ji.State != "running" {
			fmt.Fprintf(w, "event: done\ndata: %s\n\n", mustJSON(map[string]any{"exit": ji.Exit, "state": ji.State}))
			fl.Flush()
			return
		}
		time.Sleep(300 * time.Millisecond)
	}
}

func mustJSON(v any) string { b, _ := json.Marshal(v); return string(b) }

func (r *relay) handleIdent(w http.ResponseWriter, req *http.Request) {
	u, ok := r.st.identityFor(req.URL.Query().Get("jobname"))
	if !ok {
		http.Error(w, "unknown jobname", http.StatusNotFound)
		return
	}
	writeJSON(w, 200, map[string]any{"who": u.Name, "email": u.Email, "avatar": u.Avatar})
}

// handleAgents lists the agents that are online RIGHT NOW (their jobname and label). An orchestrator
// uses it to see who has come up, without waiting for all of them: it polls, and drives each agent the
// moment it appears.
func (r *relay) handleAgents(w http.ResponseWriter, req *http.Request) {
	if !r.opAuthorized(req) {
		http.Error(w, "operator key required", http.StatusUnauthorized)
		return
	}
	type agentView struct {
		Jobname string `json:"jobname"`
		Label   string `json:"label"`
		Who     string `json:"who"`
		Email   string `json:"email"`
		State   string `json:"state"`
	}
	r.mu.Lock()
	jobs := make([]*job, 0, len(r.jobs))
	names := make([]string, 0, len(r.jobs))
	for name, j := range r.jobs {
		jobs = append(jobs, j)
		names = append(names, name)
	}
	r.mu.Unlock()

	out := make([]agentView, 0, len(jobs))
	for i, j := range jobs {
		j.mu.Lock()
		if j.agent != nil {
			st := j.state
			if st == "" {
				st = "running"
			}
			out = append(out, agentView{Jobname: names[i], Label: j.label, Who: j.who, Email: j.email, State: st})
		}
		j.mu.Unlock()
	}
	writeJSON(w, 200, map[string]any{"agents": out})
}

// handleState sets a connected runner's registry state ("running" | "idle"). Used by:
//   - `ghactrl-cli sandbox`: dispatch a lingering runner, then mark it idle so `ps` shows it,
//   - a debug=true orchestration: a task that FAILED is kept alive and marked idle for inspection.
//
// Only an ONLINE agent's job can be marked; an unknown/stopped jobname is 404.
func (r *relay) handleState(w http.ResponseWriter, req *http.Request) {
	if !r.opAuthorized(req) {
		http.Error(w, "operator key required", http.StatusUnauthorized)
		return
	}
	var in struct {
		Jobname string `json:"jobname"`
		State   string `json:"state"`
	}
	if err := json.NewDecoder(req.Body).Decode(&in); err != nil {
		http.Error(w, "bad json: "+err.Error(), 400)
		return
	}
	if in.State != "running" && in.State != "idle" {
		http.Error(w, "state must be running or idle", 400)
		return
	}
	r.mu.Lock()
	j := r.jobs[in.Jobname]
	r.mu.Unlock()
	if j == nil {
		http.Error(w, "no such job", http.StatusNotFound)
		return
	}
	j.mu.Lock()
	online := j.agent != nil
	j.state = in.State
	j.mu.Unlock()
	if !online {
		http.Error(w, "job has no agent online", http.StatusConflict)
		return
	}
	log.Printf("relay: state[%s] = %s", in.Jobname, in.State)
	writeJSON(w, 200, map[string]any{"jobname": in.Jobname, "state": in.State})
}

func (r *relay) handleInfo(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, 200, map[string]any{"addr": r.addr})
}

func (r *relay) healthz(w http.ResponseWriter, _ *http.Request) { fmt.Fprintln(w, "ok") }

// TTLFromEnv reads GHACTRL_SECRET_TTL_MIN (minutes) or defaults to 10m.
func TTLFromEnv() time.Duration {
	return time.Duration(EnvInt("GHACTRL_SECRET_TTL_MIN", 10)) * time.Minute
}

func EnvInt(k string, d int) int {
	if v := os.Getenv(k); v != "" {
		var n int
		if _, err := fmt.Sscanf(v, "%d", &n); err == nil {
			return n
		}
	}
	return d
}

// Config is the relay's runtime settings.
type Config struct {
	OperatorKey string // GHACTRL_OPERATOR_KEY
	Addr        string // public wss:// URL runners dial (GHACTRL_ADDR)
	SecretTTL   time.Duration
	MaxConns    int
	MaxPerIP    int
}

// New builds a relay.
func New(c Config) *Relay {
	if c.SecretTTL <= 0 {
		c.SecretTTL = 10 * time.Minute
	}
	leaseTTL := 45 * time.Second
	if v := os.Getenv("GHACTRL_LEASE_TTL_SEC"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			leaseTTL = time.Duration(n) * time.Second
		}
	}
	return &Relay{relay: &relay{
		leases:   map[string]time.Time{},
		leaseTTL: leaseTTL,
		st:       newStore(),
		opKey:    c.OperatorKey,
		addr:     c.Addr,
		ttl:      c.SecretTTL,
		jobs:     map[string]*job{},
		connIP:   map[string]int{},
		maxAll:   c.MaxConns,
		maxPerIP: c.MaxPerIP,
	}}
}

// Relay wraps the internal state; it is safe for concurrent use.
type Relay struct{ *relay }

// Lease records that an orchestrator is still driving these jobnames (called periodically). Any jobname
// whose lease goes stale is told to stop and disconnected.
func (rl *Relay) Lease(jobnames []string) {
	now := time.Now()
	rl.relay.leaseMu.Lock()
	first := len(rl.relay.leases) == 0
	for _, j := range jobnames {
		rl.relay.leases[j] = now
	}
	rl.relay.leaseMu.Unlock()
	if first {
		go rl.relay.leaseJanitor()
	}
}

func (r *relay) leaseJanitor() {
	t := time.NewTicker(10 * time.Second)
	defer t.Stop()
	for range t.C {
		now := time.Now()
		var expired []string
		r.leaseMu.Lock()
		for j, at := range r.leases {
			if now.Sub(at) > r.leaseTTL {
				expired = append(expired, j)
				delete(r.leases, j)
			}
		}
		r.leaseMu.Unlock()
		for _, j := range expired {
			log.Printf("relay: lease for %q expired; stopping its agent", j)
			r.stopJob(j)
		}
	}
}

// stopJob asks a job's agent to finish: send Refused on its proxy channel (ghactrl proto the relay owns)
// and close the control socket. The agent exits 0 on Refused, so its run ends SUCCESS, not cancelled.
func (r *relay) stopJob(name string) {
	r.mu.Lock()
	j := r.jobs[name]
	r.mu.Unlock()
	if j == nil {
		return
	}
	j.mu.Lock()
	ag, proxy := j.agent, j.proxy
	j.mu.Unlock()
	if proxy != nil {
		proxy.sendFrame(&pb.Frame{Payload: &pb.Frame_Refused{Refused: &pb.Refused{Reason: "orchestrator gone"}}})
	}
	if ag != nil {
		time.Sleep(200 * time.Millisecond)
		ag.close()
	}
}

// SetAddr updates the public URL reported by /info (the orchestrator sets it once the tunnel is known).
func (rl *Relay) SetAddr(addr string) {
	rl.mu.Lock()
	rl.addr = addr
	rl.mu.Unlock()
}

// Handler returns the HTTP handler (routes + proxy).
func (rl *Relay) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", rl.healthz)
	mux.HandleFunc("/register", rl.handleRegister)
	mux.HandleFunc("/secret", rl.handleSecret)
	mux.HandleFunc("/info", rl.handleInfo)
	mux.HandleFunc("/ident", rl.handleIdent)
	mux.HandleFunc("/agents", rl.handleAgents)
	mux.HandleFunc("/state", rl.handleState)
	mux.HandleFunc("/lease", rl.handleLease)
	mux.HandleFunc("/probe/workflow", rl.handleProbeWorkflow)
	mux.HandleFunc("/probe/jobs", rl.handleProbeJobs)
	mux.HandleFunc("/probe/job", rl.handleProbeJob)
	mux.HandleFunc("/probe/follow", rl.handleProbeFollow)
	mux.HandleFunc("/ui", rl.handleUI)
	mux.HandleFunc("/favicon.ico", func(w http.ResponseWriter, _ *http.Request) {
		// a tiny inline SVG favicon so browsers stop 404-ing (and the tab looks right)
		w.Header().Set("Content-Type", "image/svg+xml")
		w.Header().Set("Cache-Control", "max-age=86400")
		fmt.Fprint(w, `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 32 32"><rect width="32" height="32" rx="8" fill="#4c9aff"/><text x="16" y="23" font-size="19" text-anchor="middle" fill="#fff" font-family="sans-serif">⚡</text></svg>`)
	})
	mux.HandleFunc("/ws", rl.handleWS)
	mux.HandleFunc("/", rl.rootHandler)
	return mux
}

// ListenAndServe serves until the listener is closed.
func (rl *Relay) ListenAndServe(addr string) error {
	return http.ListenAndServe(addr, rl.Handler())
}
