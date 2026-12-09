// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"witmoot/internal/forum"
)

func rehearseRestore(args []string, out io.Writer) error {
	flags := commandFlags("rehearse-restore", out)
	input := flags.String("input", "", "completed Witmoot snapshot database (required)")
	scratch := flags.String("scratch-dir", "", "parent for the disposable restore directory (defaults to the system temp directory)")
	limit := flags.Int64("max-bytes", 5<<30, "maximum snapshot size")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 || *input == "" || *limit < 1024 || *limit > 1<<50 {
		return errors.New("provide --input and a snapshot limit between 1024 bytes and 1 PiB")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := forum.RehearseRestore(ctx, *input, *scratch, *limit); err != nil {
		return err
	}
	_, err := fmt.Fprintln(out, "Witmoot restore, migrations and connection checks passed.")
	return err
}
