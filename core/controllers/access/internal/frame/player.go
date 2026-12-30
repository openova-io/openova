package frame

import (
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/chromedp"

	"github.com/openova-io/openova/core/controllers/access/web"
)

// Player is one fresh copy of the vendored player, with nothing drawn.
type Player interface {
	// Import puts the player in a state Export gave.
	Import(ctx context.Context, state []byte) error
	// Feed gives it instructions, whole ones or not.
	Feed(ctx context.Context, text []byte) error
	// Export draws what is pending and gives the player's state.
	Export(ctx context.Context) ([]byte, error)
	// PNG draws what is pending and gives the display as one PNG.
	PNG(ctx context.Context) ([]byte, error)
	Close()
}

// Browser opens players.
type Browser interface {
	Open(ctx context.Context) (Player, error)
}

//go:embed frame.html
var page []byte

// piece bounds the instructions given to the page in one call.
const piece = 256 << 10

// Chrome is a headless Chromium driven over the DevTools protocol by
// chromedp; each player is a tab of it on the page frame.html, served with
// the vendored player from a listener on the loopback address alone.
type Chrome struct {
	ctx context.Context // the browser's
	url string
}

// StartChrome starts the browser at path and the page's listener. Done of
// the returned context closes when the browser is gone; stop ends both.
func StartChrome(ctx context.Context, path string, logf func(string, ...any)) (*Chrome, context.Context, func(), error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, nil, nil, err
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/frame.html", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(page)
	})
	mux.Handle("/guacamole-common-js/", http.FileServer(http.FS(web.Files)))
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()

	opts := append(chromedp.DefaultExecAllocatorOptions[:], chromedp.ExecPath(path), chromedp.NoSandbox)
	actx, cancelAlloc := chromedp.NewExecAllocator(ctx, opts...)
	bctx, cancelBrowser := chromedp.NewContext(actx, chromedp.WithLogf(quiet(logf)), chromedp.WithErrorf(quiet(logf)))
	stop := func() {
		cancelBrowser()
		cancelAlloc()
		_ = srv.Close()
	}
	// The browser lives as long as the context of its first run: no deadline here.
	if err := chromedp.Run(bctx); err != nil {
		stop()
		return nil, nil, nil, fmt.Errorf("the browser did not start: %w", err)
	}
	return &Chrome{ctx: bctx, url: "http://" + ln.Addr().String() + "/frame.html"}, bctx, stop, nil
}

// quiet drops the one line every run of this protocol version prints.
func quiet(logf func(string, ...any)) func(string, ...any) {
	return func(format string, a ...any) {
		if s := fmt.Sprintf(format, a...); !strings.Contains(s, "IPAddressSpace") {
			logf("%s", s)
		}
	}
}

// Open opens a tab on the page, its player loaded.
func (c *Chrome) Open(ctx context.Context) (Player, error) {
	tab, cancel := chromedp.NewContext(c.ctx)
	// The tab lives as long as the context of its first run, so that run has
	// no deadline of its own: it is cut by closing the tab when ctx ends.
	created := make(chan error, 1)
	go func() { created <- chromedp.Run(tab) }()
	select {
	case err := <-created:
		if err != nil {
			cancel()
			return nil, err
		}
	case <-ctx.Done():
		cancel()
		return nil, ctx.Err()
	}
	p := &tabPlayer{tab: tab, cancel: cancel}
	if err := p.run(ctx, chromedp.Navigate(c.url), chromedp.WaitReady("body")); err != nil {
		cancel()
		return nil, fmt.Errorf("the page did not load: %w", err)
	}
	var ok bool
	if err := p.eval(ctx, `typeof F === "object" && typeof Guacamole === "object"`, &ok); err != nil || !ok {
		cancel()
		return nil, fmt.Errorf("the player did not load: %v", err)
	}
	return p, nil
}

type tabPlayer struct {
	tab    context.Context
	cancel context.CancelFunc
}

// run runs the actions in the tab within the deadline of ctx.
func (p *tabPlayer) run(ctx context.Context, actions ...chromedp.Action) error {
	tctx, cancel := context.WithCancel(p.tab)
	defer cancel()
	stop := context.AfterFunc(ctx, cancel)
	defer stop()
	err := chromedp.Run(tctx, actions...)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

func (p *tabPlayer) eval(ctx context.Context, expr string, out any) error {
	return p.run(ctx, chromedp.Evaluate(expr, out, func(e *runtime.EvaluateParams) *runtime.EvaluateParams {
		return e.WithAwaitPromise(true)
	}))
}

func (p *tabPlayer) Import(ctx context.Context, state []byte) error {
	arg, err := json.Marshal(string(state))
	if err != nil {
		return err
	}
	var ok bool
	return p.eval(ctx, "F.importState("+string(arg)+")", &ok)
}

func (p *tabPlayer) Feed(ctx context.Context, text []byte) error {
	for len(text) > 0 {
		cut := min(piece, len(text))
		for cut < len(text) && cut > 0 && !utf8.RuneStart(text[cut]) {
			cut--
		}
		if cut == 0 {
			return errors.New("the instructions are not UTF-8")
		}
		arg, err := json.Marshal(string(text[:cut]))
		if err != nil {
			return err
		}
		var ok bool
		if err := p.eval(ctx, "F.feed("+string(arg)+")", &ok); err != nil {
			return err
		}
		text = text[cut:]
	}
	return nil
}

func (p *tabPlayer) flush(ctx context.Context) error {
	var ok bool
	return p.eval(ctx, "F.flush()", &ok)
}

func (p *tabPlayer) Export(ctx context.Context) ([]byte, error) {
	if err := p.flush(ctx); err != nil {
		return nil, err
	}
	var s string
	if err := p.eval(ctx, "F.exportState()", &s); err != nil {
		return nil, err
	}
	return []byte(s), nil
}

func (p *tabPlayer) PNG(ctx context.Context) ([]byte, error) {
	if err := p.flush(ctx); err != nil {
		return nil, err
	}
	var url string
	if err := p.eval(ctx, "F.png()", &url); err != nil {
		return nil, err
	}
	const head = "data:image/png;base64,"
	if !strings.HasPrefix(url, head) {
		return nil, errors.New("the page gave no PNG")
	}
	return base64.StdEncoding.DecodeString(url[len(head):])
}

func (p *tabPlayer) Close() { p.cancel() }
