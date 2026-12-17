package runner

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/runresult"
)

// A Windows Server 2016 or 2019 has no SSH certificate path: the runner reaches it over
// HTTPS remote management (WS-Management on port 5986), as the local account
// catalyst-ops, with a password that is one entry of OpenBao per epoch:
// mounted/data/machine-ops/sa/mr-<namespace>/winrm-<namespace>.<machine>/e<n>, holding
// the password and the certificate the machine serves. The entries live in the subtree
// of the runner's own service account, which only the runner role reads and writes. A
// run reads the latest epoch n, checks the machine's certificate against the stored one,
// does its task, and as its last step stores epoch n+1 (create only: check-and-set 0)
// and sets the machine to it. A machine left at epoch n-1 by a run cut between the two
// is repaired by the next run.
const (
	winrmStoreData    = "/v1/mounted/data/machine-ops/sa/"
	winrmStoreList    = "/v1/mounted/metadata/machine-ops/sa/"
	winrmDefaultPort  = 5986
	winrmTimeout      = 60 * time.Second
	winrmMaxReply     = 512 << 10
	winrmPinType      = "x509"
	winrmComplexity   = "!Aa1" // every character class Windows counts, whatever the random part holds
	winrmFaultTimeout = "2150858793"
	winrmLead         = "HTTPS remote management, certificate checked"

	wsmanShellURI = "http://schemas.microsoft.com/wbem/wsman/1/windows/shell/cmd"
	wsmanShellNS  = "http://schemas.microsoft.com/wbem/wsman/1/windows/shell"
	wsmanCreate   = "http://schemas.xmlsoap.org/ws/2004/09/transfer/Create"
	wsmanDelete   = "http://schemas.xmlsoap.org/ws/2004/09/transfer/Delete"
	wsmanCommand  = wsmanShellNS + "/Command"
	wsmanSend     = wsmanShellNS + "/Send"
	wsmanReceive  = wsmanShellNS + "/Receive"
	wsmanSignal   = wsmanShellNS + "/Signal"
	wsmanDone     = wsmanShellNS + "/CommandState/Done"
)

// winRotateScript sets the password of catalyst-ops to the line it reads on its input,
// so the new value is never on a command line. It sets rather than changes: a change
// is refused under a minimum password age, and the old value was already proven by the
// request that runs this script.
const winRotateScript = `$p = [Console]::In.ReadLine()
([ADSI]'WinNT://./catalyst-ops,user').SetPassword($p)
'set'`

var (
	errWinRMAuth     = errors.New("the machine refused the password")
	errNotEnrolled   = errors.New("no remote-management password is stored for the machine")
	errWinRMNoAnswer = errors.New("the answer of the machine is not readable")
	// errWinRMOtherCert is a machine that serves another certificate than the stored one.
	errWinRMOtherCert = errors.New("the machine serves another certificate than the stored one")
	// errWinScript is a password script that ran and did not set the password.
	errWinScript = errors.New("the password script did not set the password")
)

// winSecret is one epoch of the machine's entry.
type winSecret struct {
	password string
	pemData  string
	cert     *x509.Certificate
}

// winStore reads and writes the epochs of one machine's entry.
type winStore struct {
	hc      *http.Client
	address string
	token   string
	key     string
}

// latest is the highest epoch stored. A store that answers 404, or lists no epoch, has
// none: errNotEnrolled. Any other failure is unknown and returned as it is.
func (s winStore) latest(ctx context.Context) (int, error) {
	var list struct {
		Data struct {
			Keys []string `json:"keys"`
		} `json:"data"`
	}
	code, err := baoRequest(ctx, s.hc, "LIST", s.address, winrmStoreList+s.key, s.token, nil, &list)
	if code == http.StatusNotFound {
		return 0, errNotEnrolled
	}
	if err != nil {
		return 0, err
	}
	n := 0
	for _, k := range list.Data.Keys {
		if e, ok := strings.CutPrefix(k, "e"); ok {
			if v, err := strconv.Atoi(e); err == nil && v > n && "e"+strconv.Itoa(v) == k {
				n = v
			}
		}
	}
	if n == 0 {
		return 0, errNotEnrolled
	}
	return n, nil
}

// read is epoch n. An epoch listed and then not found, or one without a password or a
// readable certificate, is an error: the caller writes nothing.
func (s winStore) read(ctx context.Context, n int) (winSecret, error) {
	var got struct {
		Data struct {
			Data struct {
				Password    string `json:"password"`
				Certificate string `json:"certificate"`
			} `json:"data"`
		} `json:"data"`
	}
	if _, err := baoRequest(ctx, s.hc, http.MethodGet, s.address, s.path(n), s.token, nil, &got); err != nil {
		return winSecret{}, err
	}
	sec := winSecret{password: got.Data.Data.Password, pemData: got.Data.Data.Certificate}
	if sec.password == "" {
		return winSecret{}, fmt.Errorf("epoch %d holds no password", n)
	}
	block, _ := pem.Decode([]byte(sec.pemData))
	if block == nil || block.Type != "CERTIFICATE" {
		return winSecret{}, fmt.Errorf("epoch %d holds no certificate", n)
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return winSecret{}, fmt.Errorf("epoch %d holds a certificate that is not readable: %w", n, err)
	}
	sec.cert = cert
	return sec, nil
}

// create stores epoch n only if no epoch n exists (check-and-set 0): of two runs that
// both read n-1, one stores n and the other is refused before it touches the machine.
func (s winStore) create(ctx context.Context, n int, sec winSecret) error {
	body := map[string]any{"options": map[string]int{"cas": 0},
		"data": map[string]string{"password": sec.password, "certificate": sec.pemData}}
	var out struct{}
	_, err := baoRequest(ctx, s.hc, http.MethodPost, s.address, s.path(n), s.token, body, &out)
	return err
}

func (s winStore) path(n int) string { return winrmStoreData + s.key + "/e" + strconv.Itoa(n) }

// winPin is the pin of a certificate, as the Machine keeps its host keys.
func winPin(cert *x509.Certificate) runresult.HostKey {
	sum := sha256.Sum256(cert.Raw)
	return runresult.HostKey{Type: winrmPinType, SHA256: "SHA256:" + base64.RawStdEncoding.EncodeToString(sum[:])}
}

// newWinPassword is a new password from the system's random source.
func newWinPassword() (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b) + winrmComplexity, nil
}

// winrmShell runs commands on the machine over WS-Management, one shell per command,
// trusting only the stored certificate. It is the remote shell of a scanSession.
type winrmShell struct {
	hc     *http.Client
	url    string
	secret string
}

func newWinrmShell(cfg Config, env Env, cert *x509.Certificate, secret string) *winrmShell {
	port := env.WinRMPort
	if port == 0 {
		port = winrmDefaultPort
	}
	// The machine is pinned by the bytes of the certificate it serves, not by a chain: a
	// self-signed certificate of Windows may be expired or name another host, and still
	// be the one stored. Only another certificate is refused, before any request is sent.
	pin := &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: true, //nolint:gosec // the peer is pinned by its bytes in VerifyConnection
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 || !bytes.Equal(cs.PeerCertificates[0].Raw, cert.Raw) {
				return errWinRMOtherCert
			}
			return nil
		}}
	tr := &http.Transport{TLSClientConfig: pin, DisableKeepAlives: true}
	return &winrmShell{hc: &http.Client{Timeout: winrmTimeout, Transport: tr},
		url: "https://" + net.JoinHostPort(cfg.Address, strconv.Itoa(port)) + "/wsman", secret: secret}
}

func (w *winrmShell) close() error { return nil }

// probe opens a shell and deletes it: it proves the certificate and the password.
func (w *winrmShell) probe(ctx context.Context) error {
	id, err := w.create(ctx)
	if err != nil {
		return err
	}
	_, err = w.post(ctx, wsmanDelete, id, "", "")
	return err
}

func (w *winrmShell) create(ctx context.Context) (string, error) {
	reply, err := w.post(ctx, wsmanCreate, "", `<w:OptionSet><w:Option Name="WINRS_NOPROFILE">TRUE</w:Option><w:Option Name="WINRS_CODEPAGE">65001</w:Option></w:OptionSet>`,
		`<rsp:Shell><rsp:InputStreams>stdin</rsp:InputStreams><rsp:OutputStreams>stdout stderr</rsp:OutputStreams></rsp:Shell>`)
	if err != nil {
		return "", err
	}
	id := reply.text["ShellId"]
	if id == "" {
		id = reply.text["Selector:ShellId"]
	}
	if id == "" {
		return "", errWinRMNoAnswer
	}
	return id, nil
}

// run runs one command line in a shell of its own and returns its exit code and the end
// of its error output. A command the context ends is -1 with the context's error.
func (w *winrmShell) run(ctx context.Context, command string, stdin io.Reader, stdout io.Writer) (int, string, error) {
	code, stderr, _, err := w.command(ctx, command, stdin, stdout)
	return code, stderr, err
}

// command is run that also names the shell of a command whose input was sent, empty
// before: the machine may hold the input whatever the answer to its Send, and an error
// after it may come from the command itself, as from a password script whose change
// refuses every later request.
func (w *winrmShell) command(ctx context.Context, command string, stdin io.Reader, stdout io.Writer) (int, string, string, error) {
	shell, err := w.create(ctx)
	if err != nil {
		return -1, "", "", w.ended(ctx, err)
	}
	defer w.drop(ctx, shell)
	exe, args, _ := strings.Cut(command, " ")
	reply, err := w.post(ctx, wsmanCommand, shell,
		`<w:OptionSet><w:Option Name="WINRS_CONSOLEMODE_STDIN">TRUE</w:Option><w:Option Name="WINRS_SKIP_CMD_SHELL">TRUE</w:Option></w:OptionSet>`,
		"<rsp:CommandLine><rsp:Command>"+xmlEscape(exe)+"</rsp:Command><rsp:Arguments>"+xmlEscape(args)+"</rsp:Arguments></rsp:CommandLine>")
	if err != nil {
		return -1, "", "", w.ended(ctx, err)
	}
	cmd := reply.text["CommandId"]
	if cmd == "" {
		return -1, "", "", errWinRMNoAnswer
	}
	sent := ""
	if stdin != nil {
		data, err := io.ReadAll(io.LimitReader(stdin, maxOutput))
		if err != nil {
			return -1, "", "", err
		}
		body := `<rsp:Send><rsp:Stream Name="stdin" CommandId="` + xmlEscape(cmd) + `" End="true">` + base64.StdEncoding.EncodeToString(data) + `</rsp:Stream></rsp:Send>`
		sent = shell
		if _, err := w.post(ctx, wsmanSend, shell, "", body); err != nil {
			return -1, "", sent, w.ended(ctx, err)
		}
	}
	var stderr tail
	for {
		reply, err := w.post(ctx, wsmanReceive, shell, "",
			`<rsp:Receive><rsp:DesiredStream CommandId="`+xmlEscape(cmd)+`">stdout stderr</rsp:DesiredStream></rsp:Receive>`)
		var fault *winFault
		if errors.As(err, &fault) && fault.code == winrmFaultTimeout && ctx.Err() == nil {
			continue
		}
		if err != nil {
			return -1, "", sent, w.ended(ctx, err)
		}
		for _, s := range reply.streams {
			if s.name == "stderr" {
				_, _ = stderr.Write(s.data)
				continue
			}
			if _, err := stdout.Write(s.data); err != nil {
				return -1, "", sent, err
			}
		}
		if reply.done {
			code, err := strconv.Atoi(reply.text["ExitCode"])
			if err != nil {
				return -1, "", sent, errWinRMNoAnswer
			}
			w.signal(ctx, shell, cmd)
			return code, strings.TrimSpace(string(stderr.b)), sent, nil
		}
	}
}

// drop deletes a shell, the last request of a command; one the machine does not delete
// is left to its idle timeout.
func (w *winrmShell) drop(ctx context.Context, shell string) {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), dialTimeout)
	defer cancel()
	_, _ = w.post(cctx, wsmanDelete, shell, "", "")
}

func (w *winrmShell) signal(ctx context.Context, shell, cmd string) {
	_, _ = w.post(ctx, wsmanSignal, shell, "", `<rsp:Signal CommandId="`+xmlEscape(cmd)+
		`"><rsp:Code>`+wsmanShellNS+`/signal/terminate</rsp:Code></rsp:Signal>`)
}

func (w *winrmShell) ended(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

// winFault is a SOAP fault of the machine.
type winFault struct{ code, text string }

func (f *winFault) Error() string { return "WS-Management fault " + f.code + ": " + f.text }

// post sends one WS-Management request, authenticated with the password, and reads
// the answer. Every request carries the password, so a run whose password the machine
// no longer holds is refused at its next request.
func (w *winrmShell) post(ctx context.Context, action, shell, options, body string) (winMessage, error) {
	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		return winMessage{}, err
	}
	var b strings.Builder
	b.WriteString(`<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope" xmlns:a="http://schemas.xmlsoap.org/ws/2004/08/addressing" xmlns:w="http://schemas.dmtf.org/wbem/wsman/1/wsman.xsd" xmlns:rsp="` + wsmanShellNS + `"><s:Header>`)
	b.WriteString(`<a:To>` + xmlEscape(w.url) + `</a:To><a:ReplyTo><a:Address s:mustUnderstand="true">http://schemas.xmlsoap.org/ws/2004/08/addressing/role/anonymous</a:Address></a:ReplyTo>`)
	b.WriteString(`<w:MaxEnvelopeSize s:mustUnderstand="true">153600</w:MaxEnvelopeSize><a:MessageID>uuid:` + fmt.Sprintf("%x-%x-%x-%x-%x", id[0:4], id[4:6], id[6:8], id[8:10], id[10:]) + `</a:MessageID>`)
	b.WriteString(`<w:Locale xml:lang="en-US" s:mustUnderstand="false"/><w:OperationTimeout>PT20S</w:OperationTimeout>`)
	b.WriteString(`<w:ResourceURI s:mustUnderstand="true">` + wsmanShellURI + `</w:ResourceURI><a:Action s:mustUnderstand="true">` + action + `</a:Action>`)
	if shell != "" {
		b.WriteString(`<w:SelectorSet><w:Selector Name="ShellId">` + xmlEscape(shell) + `</w:Selector></w:SelectorSet>`)
	}
	b.WriteString(options + `</s:Header><s:Body>` + body + `</s:Body></s:Envelope>`)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.url, strings.NewReader(b.String()))
	if err != nil {
		return winMessage{}, err
	}
	req.Header.Set("Content-Type", "application/soap+xml;charset=UTF-8")
	req.SetBasicAuth(SSHUser, w.secret)
	resp, err := w.hc.Do(req)
	if err != nil {
		return winMessage{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, winrmMaxReply))
	if err != nil {
		return winMessage{}, err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return winMessage{}, errWinRMAuth
	}
	reply, perr := parseWinMessage(data)
	if resp.StatusCode != http.StatusOK {
		if perr == nil && reply.fault != "" {
			return winMessage{}, &winFault{code: reply.fault, text: reply.text["Text"]}
		}
		return winMessage{}, fmt.Errorf("the machine answered %d", resp.StatusCode)
	}
	if perr != nil {
		return winMessage{}, fmt.Errorf("%w: %v", errWinRMNoAnswer, perr)
	}
	return reply, nil
}

func xmlEscape(s string) string {
	var b strings.Builder
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

// winMessage is what one WS-Management message says: the first text of each element by
// its local name (a selector by "Selector:<Name>"), the first attributes of each, the
// output streams in order and the code of a fault.
type winMessage struct {
	text    map[string]string
	attrs   map[string]map[string]string
	streams []winStream
	fault   string
	done    bool
}

type winStream struct {
	name string
	data []byte
}

func parseWinMessage(data []byte) (winMessage, error) {
	m := winMessage{text: map[string]string{}, attrs: map[string]map[string]string{}}
	dec := xml.NewDecoder(bytes.NewReader(data))
	var stack []string
	var stream *winStream
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return winMessage{}, err
		}
		switch e := tok.(type) {
		case xml.StartElement:
			attrs := map[string]string{}
			for _, a := range e.Attr {
				attrs[a.Name.Local] = a.Value
			}
			key := e.Name.Local
			if key == "Selector" {
				key = "Selector:" + attrs["Name"]
			}
			stack = append(stack, key)
			if _, seen := m.attrs[key]; !seen {
				m.attrs[key] = attrs
			}
			switch key {
			case "Stream":
				stream = &winStream{name: attrs["Name"]}
			case "WSManFault":
				m.fault = attrs["Code"]
			case "CommandState":
				m.done = m.done || attrs["State"] == wsmanDone
			}
		case xml.CharData:
			if len(stack) == 0 {
				continue
			}
			key := stack[len(stack)-1]
			if key == "Stream" && stream != nil {
				part, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(e)))
				if err != nil {
					return winMessage{}, err
				}
				stream.data = append(stream.data, part...)
				continue
			}
			if _, seen := m.text[key]; !seen && strings.TrimSpace(string(e)) != "" {
				m.text[key] = strings.TrimSpace(string(e))
			}
		case xml.EndElement:
			if len(stack) > 0 && stack[len(stack)-1] == "Stream" && stream != nil {
				m.streams = append(m.streams, *stream)
				stream = nil
			}
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
		}
	}
	return m, nil
}

// winrmRun is one run on one machine over HTTPS remote management.
type winrmRun struct {
	cfg   Config
	env   Env
	store winStore
	n     int
	cur   winSecret
}

func (r *winrmRun) shell(secret string) *winrmShell {
	return newWinrmShell(r.cfg, r.env, r.cur.cert, secret)
}

// winrmTask reads the facts of, or patches, a Windows Server 2016 or 2019 over HTTPS
// remote management, and replaces its password as the last step of every run that
// logged in.
func winrmTask(ctx context.Context, cfg Config, env Env) taskResult {
	cancelled := taskResult{outcome: runresult.Cancelled, message: "cancelled before the machine was reached"}
	if cfg.Task == TaskPatch {
		if len(cfg.PinnedHostKeys) == 0 {
			return refused("no-pinned-host-key: a patch trusts only the pinned certificate of the machine")
		}
		if cfg.OSFamily != "" && cfg.OSFamily != WindowsFamily {
			return refused(messageNotSupported + "HTTPS remote management serves Windows Server only, not " + cfg.OSFamily)
		}
		cfg.OSFamily = WindowsFamily
	}
	hc := &http.Client{Timeout: dialTimeout}
	token, err := baoLogin(ctx, cfg, env, hc)
	if ctx.Err() != nil {
		return cancelled
	}
	if err != nil {
		return taskResult{outcome: runresult.AuthFailed, message: "the OpenBao login failed: " + err.Error()}
	}
	r := &winrmRun{cfg: cfg, env: env, store: winStore{hc: hc, address: cfg.OpenBaoAddress, token: token,
		key: Principal(cfg.Machine.Namespace) + "/winrm-" + cfg.Machine.Namespace + "." + cfg.Machine.Name}}
	r.n, err = r.store.latest(ctx)
	switch {
	case ctx.Err() != nil:
		return cancelled
	case errors.Is(err, errNotEnrolled):
		return refused("not-enrolled: " + err.Error())
	case err != nil:
		return failed("the remote-management password of the machine was not read: %v", err)
	}
	if r.cur, err = r.store.read(ctx, r.n); err != nil {
		if ctx.Err() != nil {
			return cancelled
		}
		return failed("the remote-management password of the machine was not read: %v", err)
	}
	pin := winPin(r.cur.cert)
	if len(cfg.PinnedHostKeys) > 0 && !slices.Contains(cfg.PinnedHostKeys, pin) {
		return taskResult{outcome: runresult.IdentityMismatch, message: "the stored certificate of the machine at " +
			cfg.Address + " is not the one pinned on the Machine"}
	}
	if t := r.login(ctx); t != nil {
		return *t
	}
	var res taskResult
	if cfg.Task == TaskFacts {
		res = windowsFacts(ctx, cfg, env, &scanSession{remote: r.shell(r.cur.password)},
			&hostKeyCheck{pins: cfg.PinnedHostKeys, seen: &pin}, winrmLead, nil)
	} else {
		res = patchOver(ctx, cfg, env, func(ctx context.Context) (*scanSession, *taskResult) {
			sh := r.shell(r.cur.password)
			if err := sh.probe(ctx); err != nil {
				t := r.failure(ctx, err)
				return nil, &t
			}
			return &scanSession{remote: sh}, nil
		})
	}
	return r.rotate(ctx, res)
}

// login proves the password of epoch n. Only when the machine refuses it does the run
// try epoch n-1, the password of a machine whose last run stored n and was cut before
// the machine took it; the run then sets the machine to epoch n before anything else.
func (r *winrmRun) login(ctx context.Context) *taskResult {
	err := r.shell(r.cur.password).probe(ctx)
	if err == nil {
		return nil
	}
	if !errors.Is(err, errWinRMAuth) || r.n == 1 {
		t := r.failure(ctx, err)
		return &t
	}
	prev, perr := r.store.read(ctx, r.n-1)
	if perr != nil {
		if ctx.Err() != nil {
			t := taskResult{outcome: runresult.Cancelled, message: "cancelled before the machine was reached"}
			return &t
		}
		t := failed("the previous remote-management password of the machine was not read: %v", perr)
		return &t
	}
	old := r.shell(prev.password)
	if err := old.probe(ctx); err != nil {
		t := r.failure(ctx, err)
		return &t
	}
	shell, err := setWinPassword(ctx, old, r.cur.password)
	if errors.Is(err, errWinScript) {
		return r.keepPrevious(ctx, prev)
	}
	if err == nil || shell != "" {
		perr := r.took(ctx, shell, r.cur.password)
		switch {
		case perr == nil:
			return nil
		case err == nil:
			t := failed("the machine refused the password it was set back to: %v", perr)
			return &t
		}
	}
	t := r.failure(ctx, fmt.Errorf("the machine was not set back to the stored password: %w", err))
	t.outcome = runresult.Failed
	return &t
}

// keepPrevious is a machine whose password script refused the password of epoch n: the
// refusal repeats at every run, so the run carries on with epoch n-1, the password the
// machine holds, stored again as the fresh epoch n+1 that the next run reads first. The
// rotation at the end of the run then sets a new password.
func (r *winrmRun) keepPrevious(ctx context.Context, prev winSecret) *taskResult {
	kept := winSecret{password: prev.password, pemData: r.cur.pemData, cert: r.cur.cert}
	if err := r.store.create(ctx, r.n+1, kept); err != nil {
		if ctx.Err() != nil {
			t := taskResult{outcome: runresult.Cancelled, message: "cancelled before the machine was reached"}
			return &t
		}
		t := failed("the machine refused the password of epoch %d and keeps epoch %d, which was not stored again: %v",
			r.n, r.n-1, err)
		return &t
	}
	r.n, r.cur = r.n+1, kept
	return nil
}

// failure is the result of a request the machine did not serve.
func (r *winrmRun) failure(ctx context.Context, err error) taskResult {
	switch {
	case ctx.Err() != nil:
		return taskResult{outcome: runresult.Cancelled, message: "cancelled while the machine was reached"}
	case errors.Is(err, errWinRMAuth):
		return taskResult{outcome: runresult.AuthFailed, message: "the machine at " + r.cfg.Address + " refused the stored password of catalyst-ops"}
	case errors.Is(err, errWinRMOtherCert):
		return taskResult{outcome: runresult.IdentityMismatch, message: "the machine at " + r.cfg.Address +
			" serves another certificate than the stored one"}
	}
	var fault *winFault
	if errors.As(err, &fault) || errors.Is(err, errWinRMNoAnswer) {
		return failed("the machine at %s: %v", r.cfg.Address, err)
	}
	return taskResult{outcome: runresult.Unreachable, message: "the machine at " + r.cfg.Address +
		" was not reached over HTTPS remote management: " + err.Error()}
}

// rotate replaces the password, the last step of a run that logged in: epoch n+1 is
// stored first, then set on the machine, then proven. A run the context ended keeps
// epoch n. A rotation that fails fails a run that was done, keeping the evidence of a
// patch that changed the machine.
func (r *winrmRun) rotate(ctx context.Context, res taskResult) taskResult {
	if ctx.Err() != nil {
		return res
	}
	err := r.rotateOnce(ctx)
	if err == nil {
		return res
	}
	if res.outcome != runresult.Succeeded && res.outcome != runresult.NoChange {
		res.message += "; " + err.Error()
		return res
	}
	_ = os.Remove(markerPath(r.env, r.cfg.Task))
	res.outcome, res.message, res.facts = runresult.Failed, res.message+"; "+err.Error(), nil
	res.storeOnFailure = res.patch != nil && (res.patch.PackagesChanged > 0 || res.patch.Rebooted)
	return res
}

func (r *winrmRun) rotateOnce(ctx context.Context) error {
	next, err := newWinPassword()
	if err != nil {
		return fmt.Errorf("no new password was made: %w", err)
	}
	if err := r.store.create(ctx, r.n+1, winSecret{password: next, pemData: r.cur.pemData}); err != nil {
		return fmt.Errorf("the next password was not stored, the machine keeps epoch %d: %w", r.n, err)
	}
	shell, err := setWinPassword(ctx, r.shell(r.cur.password), next)
	if err == nil || (shell != "" && !errors.Is(err, errWinScript)) {
		perr := r.took(ctx, shell, next)
		switch {
		case perr == nil:
			return nil
		case err == nil:
			return fmt.Errorf("the machine refused the password of epoch %d: %w", r.n+1, perr)
		}
	}
	if errors.Is(err, errWinRMAuth) {
		return fmt.Errorf("the machine refused the password of epoch %d before it was set to epoch %d: %w", r.n, r.n+1, err)
	}
	return fmt.Errorf("the machine was not set to epoch %d, the next run sets it: %w", r.n+1, err)
}

// took proves the password secret after a set whose input was sent in shell, and closes
// that shell with it. The script sets the password as it reads its input, and from then
// on the machine refuses every later request of the script (its output, its end, the
// deletion of its shell), which carries the password it replaced: once the input was
// sent, any failure but the script's own refusal is decided by this probe. Accepted, the
// machine holds the new password; refused, the old one is still in force. A shell the
// machine does not close is left to its idle timeout.
func (r *winrmRun) took(ctx context.Context, shell, secret string) error {
	sh := r.shell(secret)
	if err := sh.probe(ctx); err != nil {
		return err
	}
	sh.drop(ctx, shell)
	return nil
}

// setWinPassword sets the password of catalyst-ops, sent on the input of the script, and
// names the shell of the script once its input was sent, empty before.
func setWinPassword(ctx context.Context, sh *winrmShell, secret string) (string, error) {
	var out bytes.Buffer
	code, stderr, shell, err := sh.command(ctx, winCommand(winRotateScript), strings.NewReader(secret+"\n"), &out)
	switch {
	case err != nil:
		return shell, err
	case code != 0:
		return shell, fmt.Errorf("%w: it exited %d: %s", errWinScript, code, stderr)
	case !strings.HasSuffix(strings.TrimSpace(out.String()), "set"):
		return shell, fmt.Errorf("%w: it did not report the change", errWinScript)
	}
	return shell, nil
}
