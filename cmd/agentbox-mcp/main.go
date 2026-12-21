// agentbox-mcp exposes one manifest-scoped coding task over stdio.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/lilong555/agentbox/internal/client"
	"github.com/lilong555/agentbox/internal/coding"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	if len(os.Args) > 1 && os.Args[1] == "manifest" {
		return issue(os.Args[2:], os.Stdout)
	}
	root := flag.String("root", "", "approved source directory")
	manifest := flag.String("manifest", "", "trusted source manifest (JSON)")
	manifestSHA256 := flag.String("manifest-sha256", "", "require these exact manifest bytes (hex SHA-256)")
	socket := flag.String("socket", "/run/agentbox/api.sock", "AgentBox administration socket")
	digest := flag.String("expected-digest", "", "require this image digest before sending source")
	flag.Parse()
	if *root == "" || *manifest == "" || flag.NArg() != 0 {
		return errors.New("usage: agentbox-mcp -root DIR -manifest FILE [-manifest-sha256 HEX] [-socket PATH] [-expected-digest DIGEST]")
	}
	f, err := os.Open(*manifest)
	if err != nil {
		return err
	}
	project, err := coding.Load(*root, f, *manifestSHA256)
	f.Close()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	c := client.New(*socket)
	defer c.Close()
	s := coding.Server(ctx, project, coding.Runner{Client: c, ExpectedDigest: *digest})
	err = s.Run(ctx, &mcp.StdioTransport{MaxLineLength: 128 << 10})
	if errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

func issue(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("manifest", flag.ContinueOnError)
	root := fs.String("root", "", "approved source directory")
	var files []coding.Source
	fs.Func("read", "read-only relative path (repeatable)", func(path string) error {
		files = append(files, coding.Source{Path: path})
		return nil
	})
	fs.Func("edit", "editable relative path (repeatable)", func(path string) error {
		files = append(files, coding.Source{Path: path, Editable: true})
		return nil
	})
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *root == "" || fs.NArg() != 0 || len(files) == 0 {
		return errors.New("usage: agentbox-mcp manifest -root DIR [-read FILE] [-edit FILE]")
	}
	m, err := coding.NewManifest(*root, files)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return enc.Encode(m)
}
