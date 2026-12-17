package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"github.com/unreallabsai/unreal-agent/harness/session"
	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
	"io"
	"time"
)

func runCold(ctx context.Context, args []string, out io.Writer) error {
	action := args[0]
	f := flag.NewFlagSet("archive "+action, flag.ContinueOnError)
	f.SetOutput(out)
	dir := f.String("sessions", "", "existing sessions directory")
	var id, key, storage, source, parent string
	var age time.Duration
	var confirmed bool
	if action == "list" {
		f.DurationVar(&age, "older-than", 0, "minimum time since archival, end and last change, e.g. 720h")
		f.StringVar(&parent, "parent", "", "only direct children of this session")
	} else {
		f.StringVar(&id, "child", "", "archived session ID")
		f.StringVar(&key, "key-file", "", "GnuPG passphrase file outside transfer storage")
		switch action {
		case "export":
			f.StringVar(&storage, "storage", "", "directory for encrypted ZIPs")
		case "release":
			f.StringVar(&source, "returned", "", "independently downloaded ZIP")
			f.BoolVar(&confirmed, "cloud-verified", false, "confirm the ZIP came from a fresh cloud download")
		case "recall":
			f.StringVar(&source, "from", "", "downloaded ZIP or directory of content-addressed ZIPs")
		}
	}
	if err := f.Parse(args[1:]); err != nil {
		return err
	}
	if *dir == "" || f.NArg() != 0 || age < 0 {
		return errors.New(archiveUsage)
	}
	s, err := localfile.OpenExisting(*dir)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(out)
	if action == "list" {
		var before time.Time
		if age > 0 {
			before = time.Now().Add(-age)
		}
		return s.ColdCandidates(ctx, before, session.ID(parent), func(c localfile.ColdCandidate) error { return enc.Encode(c) })
	}
	if id == "" || key == "" {
		return errors.New("--child and --key-file are required")
	}
	child := session.ID(id)
	switch action {
	case "export":
		ref, err := s.ExportCold(ctx, child, storage, key)
		if err != nil {
			return err
		}
		return enc.Encode(ref)
	case "release":
		if source == "" {
			return errors.New("--returned requires an independent download")
		}
		err = s.ReleaseCold(ctx, child, source, key, confirmed)
	case "recall":
		if source == "" {
			return errors.New("--from requires an archive file or directory")
		}
		err = s.RecallCold(ctx, child, source, key)
	}
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "%s %s OK\n", action, id)
	return err
}
