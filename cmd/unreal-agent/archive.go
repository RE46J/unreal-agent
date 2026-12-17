package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"

	"github.com/unreallabsai/unreal-agent/harness/sessionstore/localfile"
)

const archiveUsage = "usage: unreal-agent archive compress|restore|list|export|release|recall --sessions DIR [options] (see archive ACTION --help)"

func runArchive(ctx context.Context, args []string, out io.Writer) error {
	if len(args) > 0 {
		switch args[0] {
		case "list", "export", "release", "recall":
			return runCold(ctx, args, out)
		}
	}
	if len(args) == 0 || (args[0] != "compress" && args[0] != "restore") {
		return errors.New(archiveUsage)
	}
	flags := flag.NewFlagSet("archive "+args[0], flag.ContinueOnError)
	flags.SetOutput(out)
	dir := flags.String("sessions", "", "existing sessions directory (not sessions-archive)")
	rate := flags.Float64("mib-per-sec", 0, "pace each conversion and verification pass in decoded MiB/s (0: unlimited)")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	if *dir == "" || flags.NArg() != 0 {
		return errors.New(archiveUsage)
	}
	store, err := localfile.OpenExisting(*dir)
	if err != nil {
		return err
	}
	var changed, unchanged, busy, failed int
	err = store.ConvertArchives(ctx, args[0] == "compress", *rate, func(r localfile.ArchiveConversion) {
		switch {
		case errors.Is(r.Err, localfile.ErrWriterOwned):
			busy++
			fmt.Fprintf(out, "busy %s (retry later)\n", r.Child)
		case r.Err != nil:
			failed++
			fmt.Fprintf(out, "error %s: %v\n", r.Child, r.Err)
		case r.Changed:
			changed++
			fmt.Fprintf(out, "%s %s %d -> %d B\n", args[0], r.Child, r.Before, r.After)
		default:
			unchanged++
		}
	})
	fmt.Fprintf(out, "%s: changed=%d unchanged=%d busy=%d failed=%d\n", args[0], changed, unchanged, busy, failed)
	return err
}
