// Copyright ©2022 Evolution. All rights reserved.
// Use of this source code is governed by a MIT-style
// license that can be found in the LICENSE file.

// ease tool's run subcommand implementation.

package main

import (
	"encoding/csv"
	"errors"
	"flag"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/evolution-gaming/ease/internal/analysis"
	"github.com/evolution-gaming/ease/internal/batch"
	"github.com/evolution-gaming/ease/internal/encoding"
	"github.com/evolution-gaming/ease/internal/logging"
	"github.com/evolution-gaming/ease/internal/metric"
	"github.com/evolution-gaming/ease/internal/safelock"
	"github.com/evolution-gaming/ease/internal/tools"
	"github.com/evolution-gaming/ease/internal/vqm"
	"github.com/jszwec/csvutil"
	"gonum.org/v1/gonum/stat"
)

// CreateRunCommand will create instance of App.
func CreateRunCommand() *App {
	longHelp := `Subcommand "run" will execute encoding plan according to definition in file
provided as parameter to -plan flag and will calculate and report VQM
metrics. This flag is mandatory.

Examples:

  ease run -plan plan.json -out-dir path/to/output/dir`

	app := &App{
		fs:  flag.NewFlagSet("run", flag.ContinueOnError),
		gf:  globalFlags{},
		now: time.Now,
	}
	app.gf.Register(app.fs)
	app.fs.StringVar(&app.flPlan, "plan", "", "Encoding plan configuration file")
	app.fs.StringVar(&app.flOutDir, "out-dir", "", "Output directory to store results")
	app.fs.BoolVar(&app.flDryRun, "dry-run", false, "Do not actually run, just do checks and validation")
	app.fs.Usage = func() {
		printSubCommandUsage(longHelp, app.fs)
	}

	return app
}

// App is subcommand application context that implements Commander interface.
type App struct {
	// Configuration object
	cfg *Config
	// FlagSet instance
	fs *flag.FlagSet
	// Optional configuration file
	flPlan string
	// Output directory for analysis results
	flOutDir string
	// Global flags
	gf globalFlags
	// Dry run mode flag
	flDryRun bool
	// Batch state of the current run.
	state *batch.State
	// Cross-process batch lock, held for the whole duration of the run.
	lock *safelock.FileLock
	// Clock, overridable in tests.
	now func() time.Time
}

// init will do App state initialization.
func (a *App) init(args []string) error {
	if err := a.fs.Parse(args); err != nil {
		return &AppError{
			exitCode: 2,
			msg:      fmt.Sprintf("%s usage error", a.fs.Name()),
		}
	}

	if a.gf.Debug {
		logging.EnableDebugLogger()
	}

	// Encoding plan config file is mandatory.
	if a.flPlan == "" {
		a.fs.Usage()
		return &AppError{
			exitCode: 2,
			msg:      "mandatory option -plan is missing",
		}
	}

	// Output dir is mandatory.
	if a.flOutDir == "" {
		a.fs.Usage()
		return &AppError{
			exitCode: 2,
			msg:      "mandatory option -out-dir is missing",
		}
	}

	// Encoding plan config file should exist.
	if _, err := os.Stat(a.flPlan); err != nil {
		a.fs.Usage()
		return &AppError{
			exitCode: 2,
			msg:      fmt.Sprintf("encoding plan file does not exist? %s", err),
		}
	}

	// Do not write over an existing non-empty output directory, unless its
	// only content is ease's own batch bookkeeping directory (state and/or
	// lock) or it already contains a batch state written by this tool. In
	// those cases the run is treated as a resume of that batch.
	if isNonEmptyDir(a.flOutDir) && !batch.HasState(a.flOutDir) && hasForeignContent(a.flOutDir) {
		return &AppError{exitCode: 1, msg: fmt.Sprintf("non-empty out dir: %s", a.flOutDir)}
	}

	// Load application configuration.
	c, err := LoadConfig(a.gf.ConfFile)
	if err != nil {
		return &AppError{exitCode: 1, msg: err.Error()}
	}
	a.cfg = &c

	return nil
}

// runEncodeEntry executes the encoding stage of a single batch entry.
func (a *App) runEncodeEntry(e *batch.Entry) (metric.Record, error) {
	cmd := a.planCommand(e)
	logging.Infof("Encoding %s -> %s", e.SourceFile, e.CompressedFile)
	rr := cmd.Run()
	if ur := rr.Output(); ur != "" {
		logging.Debugf("Encoder output for %s:\n%s", e.Name, ur)
	}
	if len(rr.Errors) != 0 {
		return metric.Record{}, fmt.Errorf("encoding %s: %s", e.Name, unrollResultErrors([]encoding.RunResult{rr}))
	}

	return metric.Record{
		Name:             rr.Name,
		SourceFile:       rr.SourceFile,
		CompressedFile:   rr.CompressedFile,
		Cmd:              rr.Cmd,
		HStime:           rr.Stats.HStime,
		HUtime:           rr.Stats.HUtime,
		HElapsed:         rr.Stats.HElapsed,
		Stime:            rr.Stats.Stime,
		Utime:            rr.Stats.Utime,
		Elapsed:          rr.Stats.Elapsed,
		MaxRss:           rr.Stats.MaxRss,
		VideoDuration:    rr.VideoDuration,
		AvgEncodingSpeed: rr.AvgEncodingSpeed,
	}, nil
}

// planCommand reconstructs the executable encoder command for a batch
// entry.
func (a *App) planCommand(e *batch.Entry) encoding.EncoderCmd {
	return encoding.EncoderCmd{
		Name:           e.Name,
		SourceFile:     e.SourceFile,
		CompressedFile: e.CompressedFile,
		OutputFile:     e.OutputFile,
		LogFile:        e.LogFile,
		Cmd:            e.Cmd,
	}
}

// measureEntry executes the VQM metric stage of a single batch entry and
// returns the fully populated metric record.
func (a *App) measureEntry(e *batch.Entry, rec metric.Record) (metric.Record, error) {
	// Derive result file path.
	resFile := strings.TrimSuffix(rec.CompressedFile, filepath.Ext(rec.CompressedFile)) + "_vqm.json"
	// Create VMAF tool configuration.
	vmafCfg := vqm.FfmpegVMAFConfig{
		FfmpegPath:         a.cfg.FfmpegPath.Value(),
		FfmpegVMAFTemplate: a.cfg.FfmpegVMAFTemplate.Value(),
		ResultFile:         resFile,
	}

	vqmTool, err := vqm.NewFfmpegVMAF(&vmafCfg, rec.CompressedFile, rec.SourceFile)
	if err != nil {
		return rec, fmt.Errorf("initializing VQM tool: %w", err)
	}

	logging.Infof("Start measuring VQMs for %s", rec.CompressedFile)
	if err = vqmTool.Measure(); err != nil {
		return rec, fmt.Errorf("failed to calculate VQM for %s: %w", rec.CompressedFile, err)
	}

	res, err := vqmTool.GetMetrics()
	if err != nil {
		return rec, fmt.Errorf("getting metrics for %s: %w", rec.CompressedFile, err)
	}
	vqmUsageStat := vqmTool.UsageStat()

	fs, err := analysis.GetFrameStats(rec.CompressedFile, a.cfg.FfprobePath.Value())
	if err != nil {
		return rec, fmt.Errorf("getting per-frame stats for %s: %w", rec.CompressedFile, err)
	}

	brate, err := fs.ToBitrate()
	if err != nil {
		return rec, fmt.Errorf("getting bitrate for %s: %w", rec.CompressedFile, err)
	}

	// Update record with VQ metrics.
	rec.VQMResultFile = resFile
	rec.VQMStime = vqmUsageStat.Stime
	rec.VQMUtime = vqmUsageStat.Utime
	rec.VQMElapsed = vqmUsageStat.Elapsed

	rec.PSNRMin = res.PSNR.Min
	rec.PSNRMax = res.PSNR.Max
	rec.PSNRMean = res.PSNR.Mean
	rec.PSNRHarmonicMean = res.PSNR.HarmonicMean
	rec.PSNRStDev = res.PSNR.StDev
	rec.PSNRVariance = res.PSNR.Variance

	rec.VMAFMin = res.VMAF.Min
	rec.VMAFMax = res.VMAF.Max
	rec.VMAFMean = res.VMAF.Mean
	rec.VMAFHarmonicMean = res.VMAF.HarmonicMean
	rec.VMAFStDev = res.VMAF.StDev
	rec.VMAFVariance = res.VMAF.Variance

	rec.MS_SSIMMin = res.MS_SSIM.Min
	rec.MS_SSIMMax = res.MS_SSIM.Max
	rec.MS_SSIMMean = res.MS_SSIM.Mean
	rec.MS_SSIMHarmonicMean = res.MS_SSIM.HarmonicMean
	rec.MS_SSIMStDev = res.MS_SSIM.StDev
	rec.MS_SSIMVariance = res.MS_SSIM.Variance

	rec.BitrateMax = slices.Max(brate)
	rec.BitrateMin = slices.Min(brate)
	rec.BitrateMean = stat.Mean(brate, nil)

	logging.Infof("Done measuring VQMs for %s", rec.CompressedFile)
	return rec, nil
}

// execute runs every pending entry through its encoding and metric stages,
// persisting the batch state around each transition.
func (a *App) execute() error {
	for _, e := range a.state.PendingEntries() {
		// Encoding stage. Entries that already have a compressed artifact
		// (e.g. interrupted during the metric stage) still go through the
		// full entry flow, but the encoding command is only re-run when the
		// entry did not reach the measuring stage.
		rec := e.Record
		if e.Status != batch.StatusMeasuring {
			if err := a.state.MarkEncoding(e, a.now()); err != nil {
				return fmt.Errorf("persisting batch state: %w", err)
			}
			r, err := a.runEncodeEntry(e)
			if err != nil {
				logging.Infof("Entry failed: %s", err)
				if mErr := a.state.MarkFailed(e, err, a.now()); mErr != nil {
					return fmt.Errorf("persisting batch state: %w", mErr)
				}
				continue
			}
			rec = r
		}

		// Metric stage. The measuring status is persisted before any work,
		// so an interrupted process can never leave the entry completed. The
		// record is (re)seeded with the entry's artifact paths because an
		// interrupted measuring entry may only hold a partial record, while
		// any encoding statistics already measured are preserved.
		rec.Name = e.Name
		rec.SourceFile = e.SourceFile
		rec.CompressedFile = e.CompressedFile
		rec.Cmd = e.Cmd
		// Persist the encoding-stage record alongside the measuring status,
		// so an interruption during metric calculation keeps the encoding
		// statistics for the resumed run.
		e.Record = rec
		if err := a.state.MarkMeasuring(e, a.now()); err != nil {
			return fmt.Errorf("persisting batch state: %w", err)
		}
		rec, err := a.measureEntry(e, rec)
		if err != nil {
			logging.Infof("Entry failed: %s", err)
			if mErr := a.state.MarkFailed(e, err, a.now()); mErr != nil {
				return fmt.Errorf("persisting batch state: %w", mErr)
			}
			continue
		}

		if err := a.state.MarkCompleted(e, rec, a.now()); err != nil {
			return fmt.Errorf("persisting batch state: %w", err)
		}
	}

	if failed := a.state.FailedEntries(); len(failed) > 0 {
		names := make([]string, 0, len(failed))
		for _, e := range failed {
			names = append(names, e.Name)
		}
		return fmt.Errorf("%d batch entr(ies) failed: %s", len(failed), strings.Join(names, ", "))
	}
	return nil
}

// analyse will run analysis stage of plan execution.
func (a *App) analyse() error {
	for _, e := range a.state.Entries {
		// Failed or otherwise incomplete entries have no usable artifacts,
		// they must not break plot generation for the rest of the batch.
		if e.Status != batch.StatusCompleted {
			logging.Infof("Skip analysis for incomplete entry: %s (status=%s)", e.Name, e.Status)
			continue
		}
		v := e.Record
		// Create separate dir for results.
		base := path.Base(v.CompressedFile)
		base = strings.TrimSuffix(base, path.Ext(base))
		logging.Infof("Analysing %s", v.CompressedFile)
		resDir := path.Join(a.flOutDir, base)
		if err := os.MkdirAll(resDir, os.FileMode(0o755)); err != nil {
			return fmt.Errorf("creating directory: %w", err)
		}

		bitratePlot := path.Join(resDir, base+"_bitrate.png")
		vmafPlot := path.Join(resDir, base+"_vmaf.png")
		psnrPlot := path.Join(resDir, base+"_psnr.png")
		msssimPlot := path.Join(resDir, base+"_ms-ssim.png")

		// Need to get metadata of encoded video.
		meta, err := tools.FfprobeExtractMetadata(v.CompressedFile)
		if err != nil {
			return fmt.Errorf("extracting metadata: %w", err)
		}
		fps, err := parseFraction(meta.FrameRate)
		if err != nil {
			return fmt.Errorf("parsing frame rate: %w", err)
		}

		jsonFd, err := os.Open(v.VQMResultFile)
		if err != nil {
			return fmt.Errorf("opening VQM file: %w", err)
		}

		var frameMetrics vqm.FrameMetrics
		err = frameMetrics.FromFfmpegVMAF(jsonFd)
		// Close jsonFd file descriptor at earliest convenience. Should avoid use of defer
		// in loop in this case.
		jsonFd.Close()
		if err != nil {
			return fmt.Errorf("failed converting to FrameMetrics: %w", err)
		}

		size := len(frameMetrics)
		vmafs := make(metricXYs, 0, size)
		psnrs := make(metricXYs, 0, size)
		msssims := make(metricXYs, 0, size)
		for _, v := range frameMetrics {
			// Calculate timestamp for given frame.
			ts := float64(v.FrameNum) / fps
			vmafs = append(vmafs, metricXY{X: ts, Y: v.VMAF})
			psnrs = append(psnrs, metricXY{X: ts, Y: v.PSNR})
			msssims = append(msssims, metricXY{X: ts, Y: v.MS_SSIM})
		}

		// Since frameMetrics coming from JSON can be absent, we check for this case, e.g.
		// if all metric values are 0 then most probable case is that metric was missing
		// from source JSON. This is due to how unmarshaling works in Go.
		yIsZero := func(x metricXY) bool { return x.Y == 0 }
		skipVMAF := all(vmafs, yIsZero)
		skipPSNR := all(psnrs, yIsZero)
		skipMSSSIM := all(msssims, yIsZero)

		if err := analysis.MultiPlotBitrate(v.CompressedFile, bitratePlot, a.cfg.FfprobePath.Value()); err != nil {
			return fmt.Errorf("creating bitrate plot: %w", err)
		}
		logging.Infof("Bitrate plot done: %s", bitratePlot)

		if skipVMAF {
			logging.Info("Skip VMAF multi-plot, metric missing")
		} else {
			if err := analysis.MultiPlotVqm(vmafs, "VMAF", base, vmafPlot); err != nil {
				return fmt.Errorf("creating VMAF multiplot: %w", err)
			}
			logging.Infof("VMAF multi-plot done: %s", vmafPlot)
		}

		if skipPSNR {
			logging.Info("Skip PSNR multi-plot, metric missing")
		} else {
			if err := analysis.MultiPlotVqm(psnrs, "PSNR", base, psnrPlot); err != nil {
				return fmt.Errorf("creating PSNR multiplot: %w", err)
			}
			logging.Infof("PSNR multi-plot done: %s", psnrPlot)
		}

		if skipMSSSIM {
			logging.Info("Skip MS-SSIM multi-plot, metric missing")
		} else {
			if err := analysis.MultiPlotVqm(msssims, "MS-SSIM", base, msssimPlot); err != nil {
				return fmt.Errorf("creating MS-SSIM multiplot: %w", err)
			}
			logging.Infof("MS-SSIM multi-plot done: %s", msssimPlot)
		}
	}

	return nil
}

// reportRowCompleted is the CSV representation of a completed entry in a
// mixed (partially failed) report. It carries the historical metric columns
// plus the explicit Status/Error columns that align it with failed rows.
type reportRowCompleted struct {
	metric.Record
	Status string `csv:"Status"`
	Error  string `csv:"Error,omitempty"`
}

// reportRowFailed is the CSV representation of an entry that did not
// complete. Metric columns are left empty (never written as 0) so missing
// metrics cannot be mistaken for real, measured zero values in statistics.
type reportRowFailed struct {
	Name             string
	SourceFile       string
	CompressedFile   string
	VQMResultFile    string
	Cmd              string
	HStime           string
	HUtime           string
	HElapsed         string
	Stime            string
	Utime            string
	Elapsed          string
	VQMStime         string
	VQMUtime         string
	VQMElapsed       string
	MaxRss           string
	VideoDuration    string
	AvgEncodingSpeed string

	PSNRMin          string
	PSNRMax          string
	PSNRMean         string
	PSNRHarmonicMean string
	PSNRStDev        string
	PSNRVariance     string

	MS_SSIMMin          string
	MS_SSIMMax          string
	MS_SSIMMean         string
	MS_SSIMHarmonicMean string
	MS_SSIMStDev        string
	MS_SSIMVariance     string

	VMAFMin          string
	VMAFMax          string
	VMAFMean         string
	VMAFHarmonicMean string
	VMAFStDev        string
	VMAFVariance     string

	BitrateMin  string
	BitrateMax  string
	BitrateMean string

	Status string `csv:"Status"`
	Error  string `csv:"Error,omitempty"`
}

// saveReport writes recorded metrics to report file.
//
// The report always covers every entry of the batch. Completed entries are
// rendered with the historical metric columns; failed entries carry an
// explicit "failed" status and an empty cell for every metric instead of a
// zero value. When all entries completed the report has the exact same
// columns as before batch state was introduced.
func (a *App) saveReport() error {
	reportPath := path.Join(a.flOutDir, a.cfg.ReportFileName.Value())
	reportOut, err := os.Create(reportPath)
	if err != nil {
		return fmt.Errorf("creating CSV report file: %w", err)
	}
	defer reportOut.Close()

	w := csv.NewWriter(reportOut)
	defer w.Flush()

	anyFailed := len(a.state.FailedEntries()) > 0
	// A single encoder is used so the CSV header is written exactly once.
	enc := csvutil.NewEncoder(w)
	headerWritten := false
	writeHeader := func(row any) error {
		if headerWritten {
			return nil
		}
		headerWritten = true
		return enc.EncodeHeader(row)
	}

	for _, e := range a.state.Entries {
		if e.Status == batch.StatusCompleted {
			if !anyFailed {
				// All-success report: keep the exact historical
				// metric.Record layout, no batch-specific columns.
				row := e.Record
				if err := writeHeader(row); err != nil {
					return fmt.Errorf("writing CSV report header: %w", err)
				}
				if err := enc.Encode(row); err != nil {
					return fmt.Errorf("writing CSV report: %w", err)
				}
				continue
			}

			// Mixed report: align completed rows with the failed-row
			// columns and mark them explicitly.
			row := reportRowCompleted{
				Record: e.Record,
				Status: string(batch.StatusCompleted),
			}
			if err := writeHeader(row); err != nil {
				return fmt.Errorf("writing CSV report header: %w", err)
			}
			if err := enc.Encode(row); err != nil {
				return fmt.Errorf("writing CSV report: %w", err)
			}
			continue
		}

		row := reportRowFailed{
			Name:           e.Name,
			SourceFile:     e.SourceFile,
			CompressedFile: e.CompressedFile,
			VQMResultFile:  e.VQMResultFile,
			Cmd:            e.Cmd,
			Status:         string(batch.StatusFailed),
			Error:          e.FailureReason,
		}
		if err := writeHeader(row); err != nil {
			return fmt.Errorf("writing CSV report header: %w", err)
		}
		if err := enc.Encode(row); err != nil {
			return fmt.Errorf("writing CSV report: %w", err)
		}
	}

	return nil
}

// Run is main entry point into App execution.
func (a *App) Run(args []string) error {
	logging.Infof("ease version: %s", vInfo)
	if err := a.init(args); err != nil {
		return err
	}

	// Verify VMAF support for detected FFmpeg.
	if err := tools.CheckFfmpegVMAFSupport(a.cfg.FfmpegPath.Value()); err != nil {
		return &AppError{exitCode: 1, msg: fmt.Sprintf("FFmpeg VMAF support validation: %s", err)}
	}

	logging.Debugf("Application configuration: %+v", a.cfg)
	// Check if configuration is valid.
	if err := a.cfg.Verify(); err != nil {
		return &AppError{exitCode: 1, msg: fmt.Sprintf("configuration validation: %s", err)}
	}

	logging.Debugf("Encoding plan config file: %v", a.flPlan)

	pc, err := createPlanConfig(a.flPlan)
	if err != nil {
		return &AppError{exitCode: 1, msg: err.Error()}
	}

	// To avoid ambiguity, resolve output path to absolute representation.
	outDirPath, err := filepath.Abs(a.flOutDir)
	if err != nil {
		return &AppError{exitCode: 1, msg: err.Error()}
	}
	plan := encoding.NewPlan(pc, outDirPath)

	// Early return in "dry run" mode. No lock or batch state is created.
	if a.flDryRun {
		logging.Info("Dry run mode finished!")
		return nil
	}

	// Acquire the exclusive batch lock before creating or touching any
	// artifact. A concurrent run fails here with a non-zero exit and leaves
	// this process's state and products untouched.
	lock, err := batch.AcquireLock(outDirPath)
	if err != nil {
		if errors.Is(err, safelock.ErrLocked) {
			return &AppError{
				exitCode: 1,
				msg: fmt.Sprintf(
					"another ease run process is already working on batch directory %q; wait for it to finish or remove the stale lock %s",
					outDirPath, batch.LockFilePath(outDirPath),
				),
			}
		}
		return &AppError{exitCode: 1, msg: err.Error()}
	}
	a.lock = lock
	defer func() {
		if uErr := a.lock.Unlock(); uErr != nil {
			logging.Infof("Warning: unable to release batch lock: %s", uErr)
		}
	}()

	// Load an existing batch state for resume, otherwise create a fresh one.
	if batch.HasState(outDirPath) {
		state, lErr := batch.Load(outDirPath)
		if lErr != nil {
			return &AppError{exitCode: 1, msg: lErr.Error()}
		}
		state.Reconcile(a.now(), toEntryCommands(plan.Commands))
		a.state = state
		logging.Infof("Resuming batch in %s: %d entr(ies), %d still pending",
			outDirPath, len(state.Entries), len(state.PendingEntries()))
	} else {
		if err = plan.EnsureOutDir(); err != nil {
			return &AppError{exitCode: 1, msg: err.Error()}
		}
		a.state = batch.New(a.flPlan, outDirPath, a.now(), toEntryCommands(plan.Commands))
		if err = a.state.Save(); err != nil {
			return &AppError{exitCode: 1, msg: err.Error()}
		}
	}

	// Run encode + metric stages. Failures of individual entries are
	// recorded in the state and do not abort the whole batch.
	runErr := a.execute()

	// The report always covers the full batch, including failed entries.
	if err = a.saveReport(); err != nil {
		return &AppError{exitCode: 1, msg: err.Error()}
	}

	// Run analysis stage for the entries that completed.
	if err = a.analyse(); err != nil {
		return &AppError{exitCode: 1, msg: err.Error()}
	}

	if runErr != nil {
		return &AppError{exitCode: 1, msg: runErr.Error()}
	}

	logging.Info("Done")
	return nil
}

// toEntryCommands maps the plan's executable encoder commands onto batch
// entry commands.
func toEntryCommands(cmds []encoding.EncoderCmd) []batch.EntryCommand {
	out := make([]batch.EntryCommand, 0, len(cmds))
	for _, c := range cmds {
		out = append(out, batch.EntryCommand{
			Name:           c.Name,
			SourceFile:     c.SourceFile,
			CompressedFile: c.CompressedFile,
			OutputFile:     c.OutputFile,
			LogFile:        c.LogFile,
			Cmd:            c.Cmd,
		})
	}
	return out
}
