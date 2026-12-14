// Command ha-etilbudsavis tracks grocery offers from etilbudsavis.no with unit
// price history, keeps a pantry/recipe/shopping database, publishes it to
// Home Assistant and serves an MCP endpoint.
//
//	ha-etilbudsavis serve      run everything (sync loop, HA, web UI, MCP over HTTP)
//	ha-etilbudsavis mcp        MCP over stdio (for a local Claude client)
//	ha-etilbudsavis sync       fetch offers once
//	ha-etilbudsavis import F   import products/recipes/preferences from YAML
//	ha-etilbudsavis reanalyze  recompute unit prices of stored offers
//	ha-etilbudsavis deals      print the current verdict per product
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"ha-etilbudsavis/internal/app"
	"ha-etilbudsavis/internal/config"
	"ha-etilbudsavis/internal/deals"
	"ha-etilbudsavis/internal/ingest"
	"ha-etilbudsavis/internal/match"
	"ha-etilbudsavis/internal/mcpserver"
	"ha-etilbudsavis/internal/seed"
	"ha-etilbudsavis/internal/store"
	"ha-etilbudsavis/internal/web"
)

var version = "dev"

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "ha-etilbudsavis:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintf(os.Stderr, `usage: ha-etilbudsavis [-config ha-etilbudsavis.yaml] [-v] <command>

commands:
  serve        run sync loop, Home Assistant integration, web UI and MCP (HTTP)
  mcp          MCP server over stdio
  sync         fetch offers once
  import FILE  import products, recipes and preferences from YAML
  reanalyze    recompute unit prices for all stored offers
  deals        print the verdict for every product
  check        let Claude check this week's matched offers, and print its verdicts
  recipes      read new and changed recipes from the recipe websites (recipes.sources)
  health       exit 0 if the local server answers (for Docker)
  version
`)
}

func run() error {
	cfgPath := flag.String("config", envOr("ETILBUDSAVIS_CONFIG", ""), "config file (YAML)")
	verbose := flag.Bool("v", false, "debug logging")
	flag.Usage = usage
	flag.Parse()
	if flag.NArg() == 0 {
		usage()
		return errors.New("missing command")
	}
	level := slog.LevelInfo
	if *verbose {
		level = slog.LevelDebug
	}
	// stdout belongs to the protocol in stdio MCP mode: log to stderr.
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))

	cmd := flag.Arg(0)
	switch cmd {
	case "version":
		fmt.Println(version)
		return nil
	case "health":
		// For container health checks (the image has no curl/wget).
		addr := envOr("ETILBUDSAVIS_HTTP_ADDR", ":8080")
		if addr[0] == ':' {
			addr = "127.0.0.1" + addr
		}
		resp, err := (&http.Client{Timeout: 3 * time.Second}).Get("http://" + addr + "/healthz")
		if err != nil {
			return err
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("health: HTTP %d", resp.StatusCode)
		}
		return nil
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	a, err := app.New(cfg, log)
	if err != nil {
		return err
	}
	defer a.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	switch cmd {
	case "serve":
		return serve(ctx, a, log)
	case "mcp":
		return mcpserver.New(a, version).Run(ctx, &mcp.StdioTransport{})
	case "sync":
		run, err := a.Syncer.Sync(ctx)
		fmt.Printf("catalogs %d, offers seen %d, new %d\n", run.Catalogs, run.OffersSeen, run.OffersNew)
		return err
	case "import":
		if flag.NArg() < 2 {
			return errors.New("import needs a file")
		}
		f, err := seed.Load(flag.Arg(1))
		if err != nil {
			return err
		}
		res, err := seed.Apply(ctx, a.Store, f, time.Now())
		if err != nil {
			return err
		}
		fmt.Printf("imported %d products, %d recipes, %d preferences\n", res.Products, res.Recipes, res.Preferences)
		return nil
	case "reanalyze":
		n, err := ingest.Reanalyze(ctx, a.Store)
		fmt.Printf("reanalyzed %d offers\n", n)
		return err
	case "deals":
		return printDeals(ctx, a)
	case "recipes":
		return a.SyncRecipes(ctx)
	case "check":
		if a.Checker == nil {
			return errors.New("check needs an Anthropic API key (ai.api_key or ANTHROPIC_API_KEY)")
		}
		if err := a.Checker.CheckAll(ctx, time.Now()); err != nil {
			return err
		}
		return printChecks(ctx, a)
	}
	usage()
	return fmt.Errorf("unknown command %q", cmd)
}

func serve(ctx context.Context, a *app.App, log *slog.Logger) error {
	if err := a.ConnectMQTT(); err != nil {
		log.Error("mqtt connect failed, will keep retrying", "err", err)
	}
	server := mcpserver.New(a, version)
	mcpHandler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{Logger: log})
	ws, err := web.New(a, mcpHandler, log)
	if err != nil {
		return err
	}
	srv := &http.Server{Addr: a.Cfg.HTTP.Addr, Handler: ws.Handler(), ReadHeaderTimeout: 10 * time.Second}
	errc := make(chan error, 1)
	go func() {
		log.Info("http listening", "addr", a.Cfg.HTTP.Addr, "mcp", "/mcp", "auth", a.Cfg.HTTP.Token != "")
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errc <- err
		}
	}()
	go a.Run(ctx)
	select {
	case <-ctx.Done():
	case err := <-errc:
		return err
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return srv.Shutdown(shutdown)
}

func printDeals(ctx context.Context, a *app.App) error {
	evs, err := a.Deals.EvaluateAll(ctx, time.Now())
	if err != nil {
		return err
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "PRODUCT\tRATING\tBEST NOW\tWHERE\tLOWEST SEEN\tWEEKS")
	for _, ev := range evs {
		best, where, low := "-", "-", "-"
		if b := ev.Best; b != nil {
			best = deals.FormatKr(b.Value()) + " " + ev.Label
			where = b.Dealer
		}
		if l := ev.Stats.Lowest; l != nil {
			low = deals.FormatKr(l.Value()) + " (" + l.Dealer + ")"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%d\n", ev.Product.Name, ev.Rating, best, where, low, ev.Stats.Weeks)
	}
	return tw.Flush()
}

// printChecks lists Claude's verdicts on the offers running now.
func printChecks(ctx context.Context, a *app.App) error {
	products, err := a.Store.Products(ctx)
	if err != nil {
		return err
	}
	now := time.Now()
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "PRODUCT\tOFFER\tSTORE\tPRICE\tMATCH\tQUANTITY\tREASON")
	for _, p := range products {
		rule := match.Compile(p.Rule)
		offers, err := a.Store.OffersWithHeadingKeywords(ctx, rule.Keywords(), now)
		if err != nil {
			return err
		}
		checks, err := a.Store.OfferChecks(ctx, p.ID)
		if err != nil {
			return err
		}
		for _, o := range offers {
			if !rule.MatchText(o.Heading, o.Description, o.DealerName) || !now.Before(o.RunTill) {
				continue
			}
			ck, ok := checks[store.OfferCheckKey(p, o)]
			verdict, qty := "?", "-"
			if ok {
				verdict = map[bool]string{true: "yes", false: "NO"}[ck.Match]
				if ck.Quantity > 0 {
					qty = strconv.FormatFloat(ck.Quantity, 'f', -1, 64) + " " + string(p.Rule.Base)
				}
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", p.Name, o.Heading, o.DealerName, deals.FormatKr(o.Price), verdict, qty, ck.Reason)
		}
	}
	return tw.Flush()
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
