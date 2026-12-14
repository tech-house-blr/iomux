//go:build !windows && !linux

package probe

import (
	"context"
	"os"
	"runtime"
	"time"

	"github.com/tech-house-blr/iomux/internal/analyzer"
	"github.com/tech-house-blr/iomux/internal/model"
)

func probePlatform(_ context.Context) (*model.SystemReport, error) {
	hostname, _ := os.Hostname()
	cpuInfo, cpuidInfo := ProbeCPUID()

	report := &model.SystemReport{
		SchemaVersion: model.SchemaVersion,
		Timestamp:     time.Now().UTC(),
		Host: model.HostInfo{
			Hostname:    hostname,
			OS:          runtime.GOOS,
			Arch:        runtime.GOARCH,
			ProductName: runtime.GOOS,
		},
		CPU:   cpuInfo,
		CPUID: cpuidInfo,
		ProbeWarnings: []string{
			"Platform probe for " + runtime.GOOS + " is scheduled for Milestone 2 (Windows-first MVP).",
		},
	}

	analyzer.Analyze(report)
	return report, nil
}
