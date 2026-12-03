// Command screenshots renders README screenshots and the social preview image from a running
// blobfish test instance (see ../screenshots.sh). It drives a headless Chrome via CDP.
package main

import (
	"context"
	"encoding/base64"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/chromedp/cdproto/emulation"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/chromedp"
)

var (
	base   = env("BF_URL", "https://blobfish:8443")
	out    = env("OUT", "/out")
	assets = env("ASSETS", "/assets")
)

func env(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

func scheme(dark bool) chromedp.Action {
	v := "light"
	if dark {
		v = "dark"
	}
	return emulation.SetEmulatedMedia().WithFeatures([]*emulation.MediaFeature{{Name: "prefers-color-scheme", Value: v}})
}

func shot(name string, w, h int64, dark bool, actions ...chromedp.Action) chromedp.Action {
	return chromedp.ActionFunc(func(ctx context.Context) error {
		var buf []byte
		all := []chromedp.Action{emulation.SetDeviceMetricsOverride(w, h, 2, false), scheme(dark)}
		all = append(all, actions...)
		all = append(all, chromedp.Sleep(600*time.Millisecond), chromedp.CaptureScreenshot(&buf))
		if err := chromedp.Run(ctx, all...); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		p := filepath.Join(out, name)
		log.Printf("wrote %s (%d KB)", p, len(buf)/1024)
		return os.WriteFile(p, buf, 0o644)
	})
}

func main() {
	ctx, cancel := chromedp.NewRemoteAllocator(context.Background(), os.Getenv("CHROME_WS"))
	defer cancel()
	ctx, cancel = chromedp.NewContext(ctx)
	defer cancel()
	ctx, cancel = context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	chromedp.ListenTarget(ctx, func(ev any) { // accept confirm() dialogs
		if _, ok := ev.(*page.EventJavascriptDialogOpening); ok {
			go chromedp.Run(ctx, page.HandleJavaScriptDialog(true))
		}
	})
	snap := os.Getenv("SNAP")
	err := chromedp.Run(ctx,
		emulation.SetDeviceMetricsOverride(1440, 900, 2, false),
		shot("login-dark.png", 1440, 900, true, chromedp.Navigate(base+"/login"), chromedp.WaitVisible(`input[name=username]`)),
		// session obtained by screenshots.sh (curl login) – avoids scripting the login form
		chromedp.ActionFunc(func(ctx context.Context) error {
			return network.SetCookie("__Host-blobfish_session", os.Getenv("SESSION")).WithURL(base + "/").
				WithSecure(true).WithHTTPOnly(true).WithSameSite(network.CookieSameSiteStrict).Do(ctx)
		}),
		chromedp.Navigate(base+"/"),
		chromedp.WaitVisible(`header.top`), // only rendered when logged in
		shot("dashboard.png", 1440, 900, false, chromedp.Navigate(base+"/"), chromedp.WaitVisible(`h1`)),
		shot("dashboard-dark.png", 1440, 900, true, chromedp.Navigate(base+"/"), chromedp.WaitVisible(`h1`)),
		shot("snapshot-browser.png", 1440, 900, false, chromedp.Navigate(base+"/snapshots/1/s/"+snap+"?path=rechnungen/2026/04"), chromedp.WaitVisible(`table.browse`)),
		chromedp.Navigate(base+"/snapshots/1/s/"+snap+"?path=rechnungen"),
		chromedp.WaitVisible(`table.browse`),
		chromedp.Click(`input[name=item][value="2026"]`),
		chromedp.Click(`button[formaction$="/restore"]`),
		chromedp.WaitVisible(`select[name=target_bucket]`),
		shot("restore.png", 1440, 1000, false),
		shot("job.png", 1440, 1000, true, chromedp.Navigate(base+"/jobs/1"), chromedp.WaitVisible(`h1`)),
		shot("run.png", 1440, 900, false, chromedp.Navigate(base+"/runs/1"), chromedp.WaitVisible(`h1`)),
	)
	if err != nil {
		log.Fatal(err)
	}
	// Social preview (1280x640), rendered from an inline HTML page in the brand design.
	logo, err := os.ReadFile(filepath.Join(assets, "brand/blobfish-lockup-light.png"))
	if err != nil {
		log.Fatal(err)
	}
	mont, _ := os.ReadFile(filepath.Join(assets, "fonts/montserrat-latin.woff2"))
	inter, _ := os.ReadFile(filepath.Join(assets, "fonts/inter-latin.woff2"))
	html := strings.NewReplacer("LOGO", base64.StdEncoding.EncodeToString(logo), "MONT", base64.StdEncoding.EncodeToString(mont),
		"INTER", base64.StdEncoding.EncodeToString(inter)).Replace(socialHTML)
	var buf []byte
	if err := chromedp.Run(ctx,
		emulation.SetDeviceMetricsOverride(1280, 640, 1, false),
		chromedp.Navigate("data:text/html;base64,"+base64.StdEncoding.EncodeToString([]byte(html))),
		chromedp.Sleep(800*time.Millisecond),
		chromedp.CaptureScreenshot(&buf),
	); err != nil {
		log.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(out, "social-preview.png"), buf, 0o644); err != nil {
		log.Fatal(err)
	}
	log.Printf("wrote social-preview.png")
}

const socialHTML = `<!doctype html><html><head><meta charset="utf-8"><style>
@font-face{font-family:M;src:url(data:font/woff2;base64,MONT) format("woff2");font-weight:600 800}
@font-face{font-family:I;src:url(data:font/woff2;base64,INTER) format("woff2");font-weight:400 600}
html,body{margin:0;width:1280px;height:640px;overflow:hidden}
body{background:radial-gradient(135% 105% at 50% -12%,#12463f 0%,#0a221e 46%,#05100e 100%);color:#eef4f2;
font-family:I,sans-serif;display:flex;flex-direction:column;align-items:center;justify-content:center;text-align:center}
img{width:620px;margin-bottom:46px}
h1{font:800 46px/1.15 M,sans-serif;letter-spacing:-.015em;margin:0 0 22px;max-width:1040px}
p{font:500 24px/1.4 I,sans-serif;color:#9fb8b2;margin:0}
.k{position:absolute;bottom:34px;font:700 15px M,sans-serif;letter-spacing:.16em;text-transform:uppercase;color:#34d8c4}
</style></head><body><img src="data:image/png;base64,LOGO" alt="">
<h1>Encrypted, deduplicated backups for S3 —<br>with folder-level restore.</h1>
<p>Self-hosted · one Docker container · web UI · NFS or local repository · open source</p>
<div class="k">— Horizon Labs · hlabs.biz</div></body></html>`
