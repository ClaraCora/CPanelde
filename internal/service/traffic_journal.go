package service

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/ClaraCora/CPanelde/internal/config"
	"github.com/ClaraCora/CPanelde/internal/controlplane"
	"github.com/ClaraCora/CPanelde/internal/nlog"
)

type reportJournal struct {
	Pending  *controlplane.ReportPayload
	Buffered *controlplane.ReportPayload
}

func trafficJournalPath(cfg *config.Config) string {
	// A reused node directory must never send another machine's receipts.
	scope := sha256.Sum256([]byte(cfg.Control.MachineID))
	return filepath.Join(cfg.Kernel.ConfigDir, fmt.Sprintf("pending-traffic-%x.json", scope[:16]))
}

func (s *Service) loadReportJournal() error {
	if s.reportFile == "" || s.reportLoaded {
		return nil
	}
	data, err := os.ReadFile(s.reportFile)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err == nil {
		var state reportJournal
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.UseNumber()
		if err := dec.Decode(&state); err != nil {
			return err
		}
		if state.Pending == nil || state.Pending.BatchID == "" || (state.Buffered != nil && (state.Buffered.BatchID == "" || state.Buffered.BatchID == state.Pending.BatchID)) {
			return errors.New("invalid traffic journal")
		}
		s.pendingReport, s.bufferedReport = state.Pending, state.Buffered
	}
	s.reportLoaded = true
	return nil
}

func (s *Service) saveReportJournal(pending, buffered *controlplane.ReportPayload) error {
	if s.reportFile == "" {
		return nil
	}
	dir := filepath.Dir(s.reportFile)
	if pending == nil {
		if err := os.Remove(s.reportFile); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	} else {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return err
		}
		f, err := os.CreateTemp(dir, ".traffic-*")
		if err != nil {
			return err
		}
		defer os.Remove(f.Name())
		err = json.NewEncoder(f).Encode(reportJournal{pending, buffered})
		if err == nil {
			err = f.Sync()
		}
		closeErr := f.Close()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
		if err = os.Rename(f.Name(), s.reportFile); err != nil {
			return err
		}
	}
	// The rename/remove already committed in this process. Returning an error
	// here would re-add bytes that are already present in the visible journal.
	d, err := os.Open(dir)
	if err == nil {
		err = d.Sync()
		d.Close()
	}
	if err != nil {
		nlog.Core().Warn("sync traffic journal directory", "error", err)
	}
	return nil
}
