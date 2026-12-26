package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/MCSeekeri/scp-offline/internal/rewrite"
)

func main() {
	var inputs multiFlag
	fs := flag.NewFlagSet("scprewrite", flag.ExitOnError)
	fs.Var(&inputs, "input", "WARC file or directory (repeatable)")
	spool := fs.String("spool", "data/spool", "output spool directory")
	mainURL := fs.String("url", "https://scp-wiki-cn.wikidot.com/", "main page URL")
	name := fs.String("name", "scp-wiki-cn", "ZIM name")
	title := fs.String("title", "", "ZIM title")
	description := fs.String("description", "", "ZIM description")
	longDescription := fs.String("long-description", "", "ZIM long description")
	creator := fs.String("creator", "", "ZIM creator")
	publisher := fs.String("publisher", "", "ZIM publisher")
	lang := fs.String("lang", "zh", "ZIM language")
	date := fs.String("date", "", "ZIM date (YYYY-MM-DD, default today)")
	tags := fs.String("tags", "_ftindex:yes;_category:other", "semicolon-separated tags")
	scraper := fs.String("scraper", "scp-offline-go-rewrite", "ZIM scraper metadata")
	customCSS := fs.Bool("custom-css", true, "inject custom.css link into HTML")
	workers := fs.Int("workers", 0, "parallel rewrite workers (0 = all CPUs)")
	charsets := fs.String("charsets-to-try", "UTF-8,ISO-8859-1", "fallback charsets")
	headerBytes := fs.Int("content-header-bytes-length", 1024, "bytes to scan for charset declaration")
	deletedFile := fs.String("deleted-file", "", "optional override of deleted page URLs; default auto-discovers deleted-urls.txt in input dir or its parent")
	if err := fs.Parse(os.Args[1:]); err != nil {
		os.Exit(2)
	}
	if len(inputs) == 0 {
		fmt.Fprintln(os.Stderr, "at least one -input is required")
		os.Exit(2)
	}
	var cs []string
	for _, s := range strings.Split(*charsets, ",") {
		if s = strings.TrimSpace(s); s != "" {
			cs = append(cs, s)
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	manifest, err := rewrite.BuildSpool(ctx, rewrite.PipelineOptions{
		Inputs:                   inputs,
		SpoolDir:                 *spool,
		MainURL:                  *mainURL,
		Name:                     *name,
		Title:                    *title,
		Description:              *description,
		LongDescription:          *longDescription,
		Creator:                  *creator,
		Publisher:                *publisher,
		Language:                 *lang,
		Date:                     *date,
		Tags:                     *tags,
		Scraper:                  *scraper,
		CustomCSS:                *customCSS,
		Workers:                  *workers,
		CharsetsToTry:            cs,
		ContentHeaderBytesLength: *headerBytes,
		DeletedFile:              *deletedFile,
	})
	if err != nil {
		if errors.Is(err, context.Canceled) {
			fmt.Fprintln(os.Stderr, "interrupted: rerun the same command to rebuild the spool")
			os.Exit(130)
		}
		fmt.Fprintln(os.Stderr, "rewrite failed:", err)
		os.Exit(1)
	}
	fmt.Printf("spool ready: %s main=%s title=%q\n", *spool, manifest.MainPath, manifest.Title)
}

type multiFlag []string

func (m *multiFlag) String() string { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error {
	*m = append(*m, v)
	return nil
}
