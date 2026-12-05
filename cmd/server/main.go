// Command ghactrl-server is the relay. ONE WebSocket per job carries BOTH the control channel (operator
// sends Cmd, agent answers Out; operator sends SetProxy, agent answers ProxyAck) AND the proxy channel
// (public HTTP to <jobname>.<domain> arrives as an Http frame, the agent answers HttpResp).
//
// = THE MODEL ==========================================================================
//
//	/register   a display USER {name, email, avatar}. No auth in phase one.
//	/secret     for one DISPATCH: {jobname, user} -> a one-time SECRET (~10 min, single use). The
//	            jobname must be unused: a repeat is refused (must pick another).
//	/info       -> {addr}: the public wss:// a runner should dial.
//	/ws?role=runner&jobname=J&secret=S          the agent. Secret-auth. Uses the jobname as its session.
//	/ws?role=operator&jobname=J  + Bearer key    the operator. Fixed CLI key. Drives that jobname.
//
// The SECRET is put into the workflow dispatch inputs (PUBLIC on the run page), so: it is single-use
// (the first agent consumes it), short-lived, and carries no authority beyond "be the agent for this
// jobname". Best-effort guarantee that the real CI consumes it first (a tiny race window is accepted -
// phase one has no OIDC).
package main

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"google.golang.org/protobuf/proto"

	pb "github.com/easydev-org/ghactrl/protocol/gen"
)

// ---- users + secrets --------------------------------------------------------------------

type user struct{ Name, Email, Avatar string }

type secretState struct {
	user     string
	expires  time.Time
	consumed string // the instance id of the agent that consumed it ("" = not yet). Same inst may reconnect.
}

type store struct {
	mu      sync.Mutex
	users   map[string]user // name -> user
	secrets map[string]*secretState
	jobs    map[string]bool // jobnames that have been dispatched (uniqueness)
}

func newStore() *store {
	return &store{users: map[string]user{}, secrets: map[string]*secretState{}, jobs: map[string]bool{}}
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

// newSecret reserves the jobname and mints a one-time secret. Returns "" if the jobname is taken.
func (st *store) newSecret(jobname, username string, ttl time.Duration) (secret string, exp time.Time, ok bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.jobs[jobname] {
		return "", time.Time{}, false // jobname already dispatched
	}
	st.jobs[jobname] = true
	secret = randHex(24)
	exp = time.Now().Add(ttl)
	st.secrets[secret] = &secretState{user: username, expires: exp}
	return secret, exp, true
}

// consume checks a secret for a runner. inst identifies the agent: the first one consumes, the same one
// may reconnect, a different one is refused.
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
		return s.user, true // same agent reconnecting
	}
	return "", false // a different agent: this secret is spent
}

// ---- websocket --------------------------------------------------------------------------

type peer struct {
	conn *websocket.Conn
	send chan []byte
	once sync.Once
}

func (p *peer) close() { p.once.Do(func() { close(p.send); _ = p.conn.Close() }) }

func (p *peer) writePump() {
	ping := time.NewTicker(20 * time.Second)
	defer func() { ping.Stop(); p.close() }()
	for {
		select {
		case msg, ok := <-p.send:
			if !ok {
				_ = p.conn.WriteMessage(websocket.CloseMessage,
					websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""))
				return
			}
			_ = p.conn.SetWriteDeadline(time.Now().Add(20 * time.Second))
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

// job is one jobname's session: at most one agent and one operator, plus in-flight proxy requests.
type job struct {
	mu       sync.Mutex
	agent    *peer
	agentID  string
	operator *peer
	who      string
	email    string
	avatar   string
	pending  map[string]chan *pb.HttpResp
}

func (j *job) notifyState() {
	j.mu.Lock()
	op, has, who, email, avatar := j.operator, j.agent != nil, j.who, j.email, j.avatar
	j.mu.Unlock()
	if op != nil {
		op.sendFrame(&pb.Frame{Payload: &pb.Frame_State{State: &pb.State{
			Runner: has, Who: who, Email: email, Avatar: avatar}}})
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
	opKey    string // fixed CLI key (env GHACTRL_OPERATOR_KEY)
	addr     string // public wss:// URL (env GHACTRL_ADDR)
	ttl      time.Duration
	mu       sync.Mutex
	jobs     map[string]*job
	connMu   sync.Mutex
	connAll  int
	connIP   map[string]int
	maxAll   int
	maxPerIP int
	reqSeq   uint64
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
		j = &job{pending: map[string]chan *pb.HttpResp{}}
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
	got := ""
	if h := req.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		got = strings.TrimPrefix(h, "Bearer ")
	}
	if r.opKey == "" {
		return true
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

	ip := req.Header.Get("CF-Connecting-IP")
	if ip == "" {
		host, _, _ := net.SplitHostPort(req.RemoteAddr)
		ip = host
	}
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
	case "operator":
		if !r.opAuthorized(req) {
			r.release(ip)
			http.Error(w, "operator key required", http.StatusUnauthorized)
			return
		}
		r.serveOperator(w, req, name, ip)
	default:
		r.release(ip)
		http.Error(w, "role must be runner or operator", http.StatusBadRequest)
	}
}

func (r *relay) serveAgent(w http.ResponseWriter, req *http.Request, name, inst, username, ip string) {
	conn, err := upgrader.Upgrade(w, req, nil)
	if err != nil {
		r.release(ip)
		log.Printf("upgrade agent %q: %v", name, err)
		return
	}
	defer r.release(ip)
	p := &peer{conn: conn, send: make(chan []byte, 256)}
	go p.writePump()

	j := r.job(name)
	j.mu.Lock()
	if j.agent != nil && (inst == "" || j.agentID != inst) {
		j.mu.Unlock()
		p.sendFrame(&pb.Frame{Payload: &pb.Frame_Refused{Refused: &pb.Refused{Reason: "jobname already has an agent"}}})
		time.Sleep(300 * time.Millisecond)
		p.close()
		return
	}
	if j.agent != nil {
		j.agent.close()
	}
	j.agent, j.agentID = p, inst
	j.mu.Unlock()
	r.mu.Lock()
	u := r.st.users[username]
	r.mu.Unlock() // register happens under st.mu; read here for display
	j.mu.Lock()
	j.who, j.email, j.avatar = u.Name, u.Email, u.Avatar
	j.mu.Unlock()
	log.Printf("agent joined job %q (user %q)", name, username)
	p.sendFrame(&pb.Frame{Payload: &pb.Frame_Attached{Attached: &pb.Attached{Role: "runner", Name: u.Name, Email: u.Email, Avatar: u.Avatar}}})
	j.notifyState()

	defer func() {
		j.mu.Lock()
		if j.agent == p {
			j.agent = nil
			j.agentID = ""
			j.who = ""
			j.email = ""
			j.avatar = ""
		}
		empty := j.agent == nil && j.operator == nil
		j.mu.Unlock()
		p.close()
		j.notifyState()
		r.mu.Lock()
		if empty && r.jobs[name] == j {
			delete(r.jobs, name)
		}
		r.mu.Unlock()
		log.Printf("agent left job %q", name)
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
		switch {
		case f.GetHttpresp() != nil:
			j.deliver(f.GetHttpresp().Id, f.GetHttpresp())
		default:
			// control reply (Out/ProxyAck/Ping) -> forward to the operator
			j.mu.Lock()
			op := j.operator
			j.mu.Unlock()
			if op != nil {
				op.enqueue(msg)
			}
		}
	}
}

func (r *relay) serveOperator(w http.ResponseWriter, req *http.Request, name, ip string) {
	conn, err := upgrader.Upgrade(w, req, nil)
	if err != nil {
		r.release(ip)
		log.Printf("upgrade operator %q: %v", name, err)
		return
	}
	defer r.release(ip)
	p := &peer{conn: conn, send: make(chan []byte, 256)}
	go p.writePump()

	j := r.job(name)
	j.mu.Lock()
	if j.operator != nil {
		j.operator.close()
	}
	j.operator = p
	j.mu.Unlock()
	log.Printf("operator joined job %q", name)
	p.sendFrame(&pb.Frame{Payload: &pb.Frame_Attached{Attached: &pb.Attached{Role: "operator"}}})
	j.notifyState()

	defer func() {
		j.mu.Lock()
		if j.operator == p {
			j.operator = nil
		}
		empty := j.agent == nil && j.operator == nil
		j.mu.Unlock()
		p.close()
		j.notifyState()
		r.mu.Lock()
		if empty && r.jobs[name] == j {
			delete(r.jobs, name)
		}
		r.mu.Unlock()
		log.Printf("operator left job %q", name)
	}()

	for {
		_, msg, err := conn.ReadMessage()
		if err != nil {
			return
		}
		// forward control/setproxy frames to the agent
		j.mu.Lock()
		ag := j.agent
		j.mu.Unlock()
		if ag != nil {
			ag.enqueue(msg)
		}
	}
}

// proxyHandler serves public HTTP for <jobname>.<domain>: tunnels it down that job's agent.
func (r *relay) proxyHandler(w http.ResponseWriter, req *http.Request) {
	name := req.URL.Query().Get("jobname")
	if name == "" {
		name = req.Header.Get("X-Jobname")
	}
	if name == "" {
		host := req.Host
		if i := strings.IndexByte(host, '.'); i > 0 {
			name = host[:i]
		} else {
			name = host
		}
	}
	r.mu.Lock()
	j := r.jobs[name]
	r.mu.Unlock()
	var ag *peer
	if j != nil {
		j.mu.Lock()
		ag = j.agent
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

func (r *relay) handleInfo(w http.ResponseWriter, req *http.Request) {
	writeJSON(w, 200, map[string]any{"addr": r.addr})
}

func (r *relay) healthz(w http.ResponseWriter, _ *http.Request) { fmt.Fprintln(w, "ok") }

func envInt(k string, d int) int {
	if v := os.Getenv(k); v != "" {
		var n int
		if _, err := fmt.Sscanf(v, "%d", &n); err == nil {
			return n
		}
	}
	return d
}

func main() {
	addr := flag.String("http", ":8080", "listen address")
	flag.Parse()
	r := &relay{
		st:       newStore(),
		opKey:    os.Getenv("GHACTRL_OPERATOR_KEY"),
		addr:     os.Getenv("GHACTRL_ADDR"), // e.g. wss://relay.example.com/ws
		ttl:      time.Duration(envInt("GHACTRL_SECRET_TTL_MIN", 10)) * time.Minute,
		jobs:     map[string]*job{},
		connIP:   map[string]int{},
		maxAll:   envInt("GHACTRL_MAX_CONNS", 2000),
		maxPerIP: envInt("GHACTRL_MAX_PER_IP", 30),
	}
	if r.opKey == "" {
		log.Printf("WARNING: no GHACTRL_OPERATOR_KEY; operator auth is disabled")
	}
	if r.addr == "" {
		log.Printf("WARNING: no GHACTRL_ADDR; /info will return an empty address")
	}
	log.Printf("ghactrl-server on %s (secret ttl %s)", *addr, r.ttl)
	http.HandleFunc("/healthz", r.healthz)
	http.HandleFunc("/register", r.handleRegister)
	http.HandleFunc("/secret", r.handleSecret)
	http.HandleFunc("/info", r.handleInfo)
	http.HandleFunc("/ws", r.handleWS)
	http.HandleFunc("/", r.proxyHandler)
	log.Fatal(http.ListenAndServe(*addr, nil))
}
