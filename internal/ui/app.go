package ui

import (
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"gioui.org/app"
	"gioui.org/font"
	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/op/clip"
	"gioui.org/unit"
	"gioui.org/widget"
	"gioui.org/widget/material"

	"github.com/alphacfter/iomux/internal/assets"
	"github.com/alphacfter/iomux/internal/model"
	"github.com/alphacfter/iomux/internal/probe"
)

type activeTab int

const (
	tabOverview activeTab = iota
	tabGPUs
	tabVMs
)

// App owns the native Gio window state and live audit report.
type App struct {
	window *app.Window
	theme  *material.Theme

	mu        sync.RWMutex
	report    *model.SystemReport
	loading   bool
	exporting bool
	loadErr   string
	toastMsg  string

	tab          activeTab
	scrollList   widget.List
	btnRefresh   widget.Clickable
	btnExport    widget.Clickable
	btnTabOver   widget.Clickable
	btnTabGPUs   widget.Clickable
	btnTabVMs    widget.Clickable
	selectedVM   int
	vmRowClicks  []widget.Clickable
	vmExpandAnim []float32
	vmLastAnim   time.Time
}

// NewApp creates the native Gio application controller.
func NewApp(w *app.Window) *App {
	a := &App{
		window:     w,
		theme:      newDarkTheme(),
		loading:    true,
		tab:        tabOverview,
		selectedVM: -1,
	}
	a.scrollList.Axis = layout.Vertical
	return a
}

// Run starts the window event loop and runs the initial hardware audit.
func (a *App) Run() error {
	a.triggerAudit()

	var ops op.Ops
	for {
		switch e := a.window.Event().(type) {
		case app.ViewEvent:
			applyNativeDarkChrome(e)
		case app.DestroyEvent:
			return e.Err
		case app.FrameEvent:
			gtx := app.NewContext(&ops, e)
			a.handleClicks(gtx)
			a.layout(gtx)
			e.Frame(gtx.Ops)
		}
	}
}

func (a *App) triggerAudit() {
	a.mu.Lock()
	a.loading = true
	a.loadErr = ""
	a.mu.Unlock()
	if a.window != nil {
		a.window.Invalidate()
	}

	go func() {
		rep, err := probe.Run(context.Background())
		a.mu.Lock()
		a.loading = false
		if err != nil {
			a.loadErr = err.Error()
		} else {
			a.report = rep
		}
		a.mu.Unlock()
		if a.window != nil {
			a.window.Invalidate()
		}
	}()
}

func (a *App) exportSnapshot() {
	a.mu.Lock()
	rep := a.report
	if rep == nil || a.exporting {
		a.mu.Unlock()
		return
	}
	a.exporting = true
	a.mu.Unlock()
	if a.window != nil {
		a.window.Invalidate()
	}

	go func() {
		defer func() {
			a.mu.Lock()
			a.exporting = false
			a.mu.Unlock()
			if a.window != nil {
				a.window.Invalidate()
			}
		}()

		defaultName := fmt.Sprintf("iomux_snapshot_%s.json", time.Now().Format("20060102_150405"))
		targetPath, err := chooseSaveJSONPath(defaultName)
		if err != nil {
			if errors.Is(err, errDialogCancelled) {
				return
			}
			a.setToast("Save dialog error: " + err.Error())
			return
		}

		if err := model.WriteSnapshotJSON(targetPath, rep); err != nil {
			a.setToast("Save failed: " + err.Error())
			return
		}
		a.setToast("Saved " + filepath.Base(targetPath))
	}()
}

func (a *App) setToast(msg string) {
	a.mu.Lock()
	a.toastMsg = msg
	a.mu.Unlock()
	if a.window != nil {
		a.window.Invalidate()
	}
}

func (a *App) handleClicks(gtx layout.Context) {
	if a.btnRefresh.Clicked(gtx) {
		a.setToast("")
		a.triggerAudit()
	}
	if a.btnExport.Clicked(gtx) {
		a.exportSnapshot()
	}
	if a.btnTabOver.Clicked(gtx) {
		a.tab = tabOverview
		a.scrollList.Position = layout.Position{}
	}
	if a.btnTabGPUs.Clicked(gtx) {
		a.tab = tabGPUs
		a.scrollList.Position = layout.Position{}
	}
	if a.btnTabVMs.Clicked(gtx) {
		a.tab = tabVMs
		a.selectedVM = -1
		for i := range a.vmExpandAnim {
			a.vmExpandAnim[i] = 0
		}
		a.vmLastAnim = time.Time{}
		a.scrollList.Position = layout.Position{}
	}

	a.mu.RLock()
	vmTotal := 0
	if a.report != nil {
		vmTotal = len(a.report.Type1VMs) + len(a.report.OtherVMs)
	}
	a.mu.RUnlock()

	if vmTotal > 0 {
		if a.selectedVM >= vmTotal {
			a.selectedVM = -1
		}
		for i := range a.vmRowClicks {
			if i < vmTotal && a.vmRowClicks[i].Clicked(gtx) {
				if a.selectedVM == i {
					a.selectedVM = -1
				} else {
					a.selectedVM = i
				}
			}
		}
	} else {
		a.selectedVM = -1
	}
}

func (a *App) layout(gtx layout.Context) layout.Dimensions {
	fillBackground(gtx, Palette.Canvas)

	a.mu.RLock()
	rep := a.report
	loading := a.loading
	exporting := a.exporting
	loadErr := a.loadErr
	toast := a.toastMsg
	a.mu.RUnlock()

	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return a.layoutHeader(gtx, rep, loading, exporting, toast)
		}),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return a.layoutTabs(gtx, rep)
		}),
		layout.Rigid(divider),
		layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
			if loading && rep == nil {
				return a.layoutCenterMessage(gtx, "Scanning GPUs, MUX topology, IOMMU groups, and hypervisors...", Palette.TextMuted)
			}
			if loadErr != "" && rep == nil {
				return a.layoutCenterMessage(gtx, "Audit failed: "+loadErr, Palette.StatusRed)
			}
			if rep == nil {
				return layout.Dimensions{}
			}
			return a.layoutBody(gtx, rep)
		}),
	)
}

func formatHostSubtitle(rep *model.SystemReport) string {
	if rep == nil {
		return "Scanning host hardware, hypervisors, and GPUs..."
	}
	cpu := strings.NewReplacer("(R)", "", "(TM)", "", "-", " ").Replace(rep.CPU.BrandName)
	cpu = strings.Join(strings.Fields(cpu), " ")

	if strings.EqualFold(rep.Host.OS, "linux") {
		parts := []string{rep.Host.ProductName}
		if rep.Host.KernelVersion != "" {
			parts = append(parts, "Kernel "+rep.Host.KernelVersion)
		}
		if cpu != "" {
			parts = append(parts, cpu)
		}
		if rep.Host.IsElevated {
			parts = append(parts, "root")
		}
		return strings.Join(parts, " · ")
	}

	priv := "Standard User"
	if rep.Host.IsElevated {
		priv = "Administrator"
	}
	osLabel := strings.TrimSpace(rep.Host.ProductName + " " + rep.Host.DisplayVersion)
	return fmt.Sprintf("%s · %s · %s", osLabel, cpu, priv)
}

func (a *App) layoutHeader(gtx layout.Context, rep *model.SystemReport, loading, exporting bool, toast string) layout.Dimensions {
	return layout.Inset{Top: unit.Dp(16), Bottom: unit.Dp(8), Left: unit.Dp(24), Right: unit.Dp(24)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
		return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return iconBox(gtx, assets.IconAppLogo, unit.Dp(36))
			}),
			layout.Rigid(layout.Spacer{Width: unit.Dp(12)}.Layout),
			layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
				return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						l := material.H6(a.theme, "IOMux")
						l.TextSize = unit.Sp(16)
						l.Font.Weight = font.Bold
						l.Color = Palette.TextPrimary
						return l.Layout(gtx)
					}),
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						l := material.Body2(a.theme, formatHostSubtitle(rep))
						l.TextSize = unit.Sp(11.5)
						l.Color = Palette.TextMuted
						l.MaxLines = 1
						return l.Layout(gtx)
					}),
				)
			}),
			layout.Rigid(layout.Spacer{Width: unit.Dp(12)}.Layout),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				if toast == "" {
					return layout.Dimensions{}
				}
				return layout.Inset{Right: unit.Dp(12)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
					l := material.Body2(a.theme, toast)
					l.TextSize = unit.Sp(11)
					l.Color = Palette.StatusGreen
					return l.Layout(gtx)
				})
			}),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				lbl := "Refresh"
				if loading {
					lbl = "Scanning..."
				}
				return flatButton(gtx, a.theme, &a.btnRefresh, lbl, true)
			}),
			layout.Rigid(layout.Spacer{Width: unit.Dp(8)}.Layout),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				expLbl := "Export JSON"
				if exporting {
					expLbl = "Saving..."
				}
				return flatButton(gtx, a.theme, &a.btnExport, expLbl, false)
			}),
		)
	})
}

func (a *App) layoutTabs(gtx layout.Context, rep *model.SystemReport) layout.Dimensions {
	vmCount := 0
	gpuCount := 0
	if rep != nil {
		vmCount = len(rep.Type1VMs) + len(rep.OtherVMs)
		gpuCount = len(rep.GPUs)
	}

	return layout.Inset{Left: unit.Dp(24), Right: unit.Dp(24)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
		return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return tabItem(gtx, a.theme, &a.btnTabOver, "Overview", a.tab == tabOverview)
			}),
			layout.Rigid(layout.Spacer{Width: unit.Dp(22)}.Layout),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return tabItem(gtx, a.theme, &a.btnTabGPUs, fmt.Sprintf("GPUs (%d)", gpuCount), a.tab == tabGPUs)
			}),
			layout.Rigid(layout.Spacer{Width: unit.Dp(22)}.Layout),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return tabItem(gtx, a.theme, &a.btnTabVMs, fmt.Sprintf("VMs (%d)", vmCount), a.tab == tabVMs)
			}),
		)
	})
}

func (a *App) layoutCenterMessage(gtx layout.Context, msg string, c color.NRGBA) layout.Dimensions {
	return layout.Center.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
		l := material.Body1(a.theme, msg)
		l.Color = c
		return l.Layout(gtx)
	})
}

func (a *App) layoutBody(gtx layout.Context, rep *model.SystemReport) layout.Dimensions {
	var items []layout.Widget
	switch a.tab {
	case tabOverview:
		items = a.overviewSections(rep)
	case tabGPUs:
		items = a.gpusSections(rep)
	case tabVMs:
		items = a.vmsSections(rep)
	}

	listStyle := material.List(a.theme, &a.scrollList)
	listStyle.ScrollbarStyle.Indicator.Color = Palette.BorderStrong
	listStyle.ScrollbarStyle.Indicator.HoverColor = Palette.TextMuted
	listStyle.ScrollbarStyle.Track.Color = color.NRGBA{}

	return layout.Inset{Top: unit.Dp(18), Left: unit.Dp(24), Right: unit.Dp(14), Bottom: unit.Dp(18)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
		return listStyle.Layout(gtx, len(items), func(gtx layout.Context, idx int) layout.Dimensions {
			return layout.Inset{Bottom: unit.Dp(12), Right: unit.Dp(10)}.Layout(gtx, items[idx])
		})
	})
}

func (a *App) overviewSections(rep *model.SystemReport) []layout.Widget {
	var items []layout.Widget

	// 1. Hero System & Hypervisor Control Card (includes OS Type & Kernel)
	items = append(items, func(gtx layout.Context) layout.Dimensions {
		return a.layoutControlCard(gtx, rep)
	})

	// 2. Display MUX & Dynamic dMUX Card
	if rep.DisplayMux.Applicable {
		items = append(items, func(gtx layout.Context) layout.Dimensions {
			return sectionHeading(gtx, a.theme, "Display MUX & Dynamic dMUX")
		})
		items = append(items, func(gtx layout.Context) layout.Dimensions {
			return a.layoutDisplayMuxCard(gtx, rep.DisplayMux)
		})
	}

	// 3. Detected GPUs Quick Summary
	if len(rep.GPUs) > 0 {
		items = append(items, func(gtx layout.Context) layout.Dimensions {
			return sectionHeading(gtx, a.theme, "Detected Graphics Hardware")
		})
		items = append(items, func(gtx layout.Context) layout.Dimensions {
			return a.layoutGPUOverviewList(gtx, rep.GPUs)
		})
	}

	// 4. Active / Installed Virtualization Stack
	var activeStack []model.HypervisorEntry
	for _, h := range rep.Hypervisors {
		if h.Installed || h.Active || h.OwnsRingMinus1 {
			activeStack = append(activeStack, h)
		}
	}
	if len(activeStack) > 0 {
		items = append(items, func(gtx layout.Context) layout.Dimensions {
			return sectionHeading(gtx, a.theme, "Virtualization Stack")
		})
		items = append(items, func(gtx layout.Context) layout.Dimensions {
			return a.layoutHypervisorsList(gtx, activeStack)
		})
	}

	// 5. Active driver conflicts only
	var conflicts []model.DiagnosticFinding
	for _, f := range rep.Findings {
		if f.Severity == "error" {
			conflicts = append(conflicts, f)
		}
	}
	if len(conflicts) > 0 {
		items = append(items, func(gtx layout.Context) layout.Dimensions {
			return sectionHeading(gtx, a.theme, "Active Conflicts")
		})
		items = append(items, func(gtx layout.Context) layout.Dimensions {
			return a.layoutFindingsPanel(gtx, conflicts)
		})
	}

	// 6. Probe Warnings
	if len(rep.ProbeWarnings) > 0 {
		items = append(items, func(gtx layout.Context) layout.Dimensions {
			return panel(gtx, layout.UniformInset(unit.Dp(12)), func(gtx layout.Context) layout.Dimensions {
				var rows []layout.FlexChild
				for i, w := range rep.ProbeWarnings {
					msg := w
					top := unit.Dp(0)
					if i > 0 {
						top = unit.Dp(4)
					}
					rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						return layout.Inset{Top: top}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
							l := material.Body2(a.theme, "Note: "+msg)
							l.TextSize = unit.Sp(11)
							l.Color = Palette.TextMuted
							return l.Layout(gtx)
						})
					}))
				}
				return layout.Flex{Axis: layout.Vertical}.Layout(gtx, rows...)
			})
		})
	}

	return items
}

func (a *App) layoutControlCard(gtx layout.Context, rep *model.SystemReport) layout.Dimensions {
	iconKey := assets.IconForHypervisor(rep.Control.ControllerID)

	badgeText := rep.Control.StatusBadge
	if badgeText == "" {
		if rep.Control.RingMinus1Active {
			badgeText = "Active"
		} else {
			badgeText = "Bare Metal"
		}
	}

	badgeCol := Palette.StatusGreen
	if !rep.Control.RingMinus1Active || rep.Control.ControllerID == "vbs" || rep.Control.ControllerID == "nested" {
		badgeCol = Palette.StatusAmber
	}

	return panel(gtx, layout.UniformInset(unit.Dp(18)), func(gtx layout.Context) layout.Dimensions {
		children := []layout.FlexChild{
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						return iconBox(gtx, iconKey, unit.Dp(52))
					}),
					layout.Rigid(layout.Spacer{Width: unit.Dp(16)}.Layout),
					layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
						return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
							layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
									layout.Rigid(func(gtx layout.Context) layout.Dimensions {
										l := material.Body2(a.theme, "SYSTEM & HYPERVISOR CONTROL")
										l.TextSize = unit.Sp(10.5)
										l.Font.Weight = font.Bold
										l.Color = Palette.TextMuted
										return l.Layout(gtx)
									}),
									layout.Rigid(layout.Spacer{Width: unit.Dp(12)}.Layout),
									layout.Rigid(func(gtx layout.Context) layout.Dimensions {
										return statusLabel(gtx, a.theme, badgeText, badgeCol)
									}),
								)
							}),
							layout.Rigid(layout.Spacer{Height: unit.Dp(4)}.Layout),
							layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								l := material.H5(a.theme, rep.Control.PrimaryController)
								l.TextSize = unit.Sp(18.5)
								l.Font.Weight = font.Bold
								l.Color = Palette.TextPrimary
								return l.Layout(gtx)
							}),
							layout.Rigid(layout.Spacer{Height: unit.Dp(4)}.Layout),
							layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								l := material.Body2(a.theme, rep.Control.Summary)
								l.TextSize = unit.Sp(12)
								l.Color = Palette.TextBody
								return l.Layout(gtx)
							}),
						)
					}),
				)
			}),
		}

		if len(rep.Control.Facts) > 0 {
			var factCols []layout.FlexChild
			for i, fact := range rep.Control.Facts {
				f := fact
				if i > 0 {
					factCols = append(factCols, layout.Rigid(layout.Spacer{Width: unit.Dp(14)}.Layout))
				}
				factCols = append(factCols, layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
					return kvBlock(gtx, a.theme, f.Label, f.Value, Palette.TextPrimary)
				}))
			}
			children = append(children,
				layout.Rigid(layout.Spacer{Height: unit.Dp(14)}.Layout),
				layout.Rigid(divider),
				layout.Rigid(layout.Spacer{Height: unit.Dp(12)}.Layout),
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return layout.Flex{Axis: layout.Horizontal}.Layout(gtx, factCols...)
				}),
			)
		}

		return layout.Flex{Axis: layout.Vertical}.Layout(gtx, children...)
	})
}

func (a *App) layoutDisplayMuxCard(gtx layout.Context, m model.DisplayMuxInfo) layout.Dimensions {
	muxCol := statusColor(m.MUXStatus)
	dmuxCol := statusColor(m.DMUXStatus)
	routeCol := statusColor(m.ActiveRoute)

	portsVal := "None Wired"
	if len(m.DGPUWiredPorts) > 0 {
		portsVal = strings.Join(m.DGPUWiredPorts, ", ")
	} else if !m.IsLaptop {
		portsVal = "Standard GPU Outputs"
	}

	return panel(gtx, layout.UniformInset(unit.Dp(16)), func(gtx layout.Context) layout.Dimensions {
		children := []layout.FlexChild{
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return layout.Flex{Axis: layout.Horizontal}.Layout(gtx,
					layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
						return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
							layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								l := material.Body2(a.theme, "Hardware MUX")
								l.TextSize = unit.Sp(11)
								l.Color = Palette.TextMuted
								return l.Layout(gtx)
							}),
							layout.Rigid(layout.Spacer{Height: unit.Dp(4)}.Layout),
							layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								return statusLabel(gtx, a.theme, m.MUXStatus, muxCol)
							}),
						)
					}),
					layout.Rigid(layout.Spacer{Width: unit.Dp(14)}.Layout),
					layout.Flexed(1.15, func(gtx layout.Context) layout.Dimensions {
						return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
							layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								l := material.Body2(a.theme, "Dynamic dMUX")
								l.TextSize = unit.Sp(11)
								l.Color = Palette.TextMuted
								return l.Layout(gtx)
							}),
							layout.Rigid(layout.Spacer{Height: unit.Dp(4)}.Layout),
							layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								return statusLabel(gtx, a.theme, m.DMUXStatus, dmuxCol)
							}),
						)
					}),
					layout.Rigid(layout.Spacer{Width: unit.Dp(14)}.Layout),
					layout.Flexed(1.1, func(gtx layout.Context) layout.Dimensions {
						return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
							layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								l := material.Body2(a.theme, "Active Display Route")
								l.TextSize = unit.Sp(11)
								l.Color = Palette.TextMuted
								return l.Layout(gtx)
							}),
							layout.Rigid(layout.Spacer{Height: unit.Dp(4)}.Layout),
							layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								return statusLabel(gtx, a.theme, m.ActiveRoute, routeCol)
							}),
						)
					}),
					layout.Rigid(layout.Spacer{Width: unit.Dp(14)}.Layout),
					layout.Flexed(0.95, func(gtx layout.Context) layout.Dimensions {
						return kvBlock(gtx, a.theme, "Direct dGPU Ports", portsVal, Palette.TextPrimary)
					}),
				)
			}),
		}

		if m.Notes != "" {
			note := m.Notes
			if len(m.Signals) > 0 {
				note += " Detected via: " + strings.Join(m.Signals, ", ") + "."
			}
			children = append(children,
				layout.Rigid(layout.Spacer{Height: unit.Dp(12)}.Layout),
				layout.Rigid(divider),
				layout.Rigid(layout.Spacer{Height: unit.Dp(10)}.Layout),
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					l := material.Body2(a.theme, note)
					l.TextSize = unit.Sp(11.5)
					l.Color = Palette.TextMuted
					return l.Layout(gtx)
				}),
			)
		}

		return layout.Flex{Axis: layout.Vertical}.Layout(gtx, children...)
	})
}

func (a *App) layoutGPUOverviewList(gtx layout.Context, gpus []model.GPUDevice) layout.Dimensions {
	return panel(gtx, layout.Inset{Top: unit.Dp(4), Bottom: unit.Dp(4), Left: unit.Dp(16), Right: unit.Dp(16)}, func(gtx layout.Context) layout.Dimensions {
		var rows []layout.FlexChild
		for i, g := range gpus {
			gpu := g
			if i > 0 {
				rows = append(rows, layout.Rigid(divider))
			}
			rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				drv := strings.ReplaceAll(gpu.KernelDriver, "-", "_")
				if drv == "" {
					drv = gpu.WDDMVersion
				}
				sub := gpu.VRAMDisplay
				if drv != "" {
					sub += " · " + drv
				}
				if gpu.LocationPath != "" {
					sub += " · " + gpu.LocationPath
				}
				if gpu.IsPrimaryDisplay {
					sub += " · Host Display"
				} else if gpu.IsDiscrete {
					sub += " · Discrete GPU"
				}

				monLabel, monDetail, monCol := formatGPUDisplayStatus(gpu)

				statusTxt := ""
				statusCol := Palette.StatusNeutral
				if len(gpu.Readiness.Checks) > 0 {
					statusTxt = gpu.Readiness.Checks[0].Status
					statusCol = statusColor(statusTxt)
				}

				cleanName := strings.ReplaceAll(gpu.Name, "-", " ")

				return layout.Inset{Top: unit.Dp(11), Bottom: unit.Dp(11)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
					return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
						layout.Rigid(func(gtx layout.Context) layout.Dimensions {
							return iconBox(gtx, assets.IconForGPUVendor(gpu.VendorKey), unit.Dp(36))
						}),
						layout.Rigid(layout.Spacer{Width: unit.Dp(12)}.Layout),
						layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
							return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
								layout.Rigid(func(gtx layout.Context) layout.Dimensions {
									l := material.Body1(a.theme, cleanName)
									l.TextSize = unit.Sp(13)
									l.Font.Weight = font.SemiBold
									l.Color = Palette.TextPrimary
									return l.Layout(gtx)
								}),
								layout.Rigid(layout.Spacer{Height: unit.Dp(2)}.Layout),
								layout.Rigid(func(gtx layout.Context) layout.Dimensions {
									l := material.Body2(a.theme, sub)
									l.TextSize = unit.Sp(11)
									l.Color = Palette.TextMuted
									return l.Layout(gtx)
								}),
							)
						}),
						layout.Rigid(layout.Spacer{Width: unit.Dp(16)}.Layout),
						layout.Flexed(0.62, func(gtx layout.Context) layout.Dimensions {
							return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
								layout.Rigid(func(gtx layout.Context) layout.Dimensions {
									return statusLabel(gtx, a.theme, monLabel, monCol)
								}),
								layout.Rigid(layout.Spacer{Height: unit.Dp(2)}.Layout),
								layout.Rigid(func(gtx layout.Context) layout.Dimensions {
									l := material.Body2(a.theme, monDetail)
									l.TextSize = unit.Sp(10.5)
									l.Color = Palette.TextMuted
									l.MaxLines = 1
									return l.Layout(gtx)
								}),
							)
						}),
						layout.Rigid(layout.Spacer{Width: unit.Dp(16)}.Layout),
						layout.Rigid(func(gtx layout.Context) layout.Dimensions {
							if statusTxt == "" {
								return layout.Dimensions{}
							}
							return statusLabel(gtx, a.theme, statusTxt, statusCol)
						}),
					)
				})
			}))
		}
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx, rows...)
	})
}

func formatGPUDisplayStatus(g model.GPUDevice) (label, detail string, col color.NRGBA) {
	if len(g.AttachedDisplays) == 0 {
		if len(g.ConnectedOutputs) > 0 {
			return strings.Join(g.ConnectedOutputs, ", ") + " · Connected", "Monitor Hooked Up", Palette.StatusGreen
		}
		if g.IsDiscrete {
			return "No Monitor", "Idle · Free for Passthrough", Palette.TextDim
		}
		return "No Monitor", "No Display Attached", Palette.TextDim
	}

	if len(g.AttachedDisplays) == 1 {
		d := g.AttachedDisplays[0]
		lbl := d.Port + " · " + d.Status
		det := d.Name
		if d.Resolution != "" {
			if det != "" {
				det += " · " + d.Resolution
			} else {
				det = d.Resolution
			}
		}
		c := Palette.StatusGreen
		if d.Status == "Standby" {
			c = Palette.StatusAmber
		} else if d.Status != "Active" {
			c = Palette.StatusNeutral
		}
		return lbl, det, c
	}

	var ports []string
	anyActive := false
	for _, d := range g.AttachedDisplays {
		ports = append(ports, d.Port)
		if d.Status == "Active" {
			anyActive = true
		}
	}
	st := "Connected"
	c := Palette.StatusNeutral
	if anyActive {
		st = "Active"
		c = Palette.StatusGreen
	}
	return fmt.Sprintf("%d Monitors · %s", len(g.AttachedDisplays), st), strings.Join(ports, ", "), c
}

func (a *App) layoutHypervisorsList(gtx layout.Context, list []model.HypervisorEntry) layout.Dimensions {
	return panel(gtx, layout.Inset{Top: unit.Dp(4), Bottom: unit.Dp(4), Left: unit.Dp(16), Right: unit.Dp(16)}, func(gtx layout.Context) layout.Dimensions {
		var rows []layout.FlexChild
		for i, h := range list {
			entry := h
			if i > 0 {
				rows = append(rows, layout.Rigid(divider))
			}
			rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return a.layoutHypervisorRow(gtx, entry)
			}))
		}
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx, rows...)
	})
}

func (a *App) layoutHypervisorRow(gtx layout.Context, h model.HypervisorEntry) layout.Dimensions {
	dotCol := statusColor(h.ConflictLevel)
	if (h.OwnsRingMinus1 || h.Active) && h.ConflictLevel == "none" {
		dotCol = Palette.StatusGreen
	}

	var runningMods []string
	for _, d := range h.Drivers {
		if d.Running {
			runningMods = append(runningMods, strings.ReplaceAll(d.Name, "-", "_"))
		}
	}
	subtext := h.ConflictNote
	if len(runningMods) > 0 {
		if subtext != "" {
			subtext += " · Modules: " + strings.Join(runningMods, ", ")
		} else {
			subtext = "Modules: " + strings.Join(runningMods, ", ")
		}
	}

	return layout.Inset{Top: unit.Dp(11), Bottom: unit.Dp(11)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
		return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return iconBox(gtx, assets.IconForHypervisor(h.ID), unit.Dp(36))
			}),
			layout.Rigid(layout.Spacer{Width: unit.Dp(12)}.Layout),
			layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
				return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
							layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								l := material.Body1(a.theme, h.Name)
								l.TextSize = unit.Sp(13)
								l.Font.Weight = font.SemiBold
								l.Color = Palette.TextPrimary
								return l.Layout(gtx)
							}),
							layout.Rigid(layout.Spacer{Width: unit.Dp(8)}.Layout),
							layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								l := material.Body2(a.theme, h.Category)
								l.TextSize = unit.Sp(11)
								l.Color = Palette.TextDim
								return l.Layout(gtx)
							}),
						)
					}),
					layout.Rigid(layout.Spacer{Height: unit.Dp(2)}.Layout),
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						l := material.Body2(a.theme, subtext)
						l.TextSize = unit.Sp(11)
						l.Color = Palette.TextMuted
						return l.Layout(gtx)
					}),
				)
			}),
			layout.Rigid(layout.Spacer{Width: unit.Dp(14)}.Layout),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return statusLabel(gtx, a.theme, h.Mode, dotCol)
			}),
		)
	})
}

func (a *App) layoutFindingsPanel(gtx layout.Context, list []model.DiagnosticFinding) layout.Dimensions {
	return panel(gtx, layout.Inset{Top: unit.Dp(4), Bottom: unit.Dp(4), Left: unit.Dp(16), Right: unit.Dp(16)}, func(gtx layout.Context) layout.Dimensions {
		var rows []layout.FlexChild
		for i, f := range list {
			item := f
			if i > 0 {
				rows = append(rows, layout.Rigid(divider))
			}
			rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				col := statusColor(item.Severity)
				hint := item.ActionHint
				if hint == "" {
					hint = item.Detail
				}
				return layout.Inset{Top: unit.Dp(10), Bottom: unit.Dp(10)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
					return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
						layout.Rigid(func(gtx layout.Context) layout.Dimensions {
							return statusLabel(gtx, a.theme, item.Title, col)
						}),
						layout.Rigid(layout.Spacer{Height: unit.Dp(3)}.Layout),
						layout.Rigid(func(gtx layout.Context) layout.Dimensions {
							l := material.Body2(a.theme, hint)
							l.TextSize = unit.Sp(11.5)
							l.Color = Palette.TextMuted
							return l.Layout(gtx)
						}),
					)
				})
			}))
		}
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx, rows...)
	})
}

func (a *App) gpusSections(rep *model.SystemReport) []layout.Widget {
	var items []layout.Widget

	if len(rep.GPUs) == 0 {
		items = append(items, func(gtx layout.Context) layout.Dimensions {
			return panel(gtx, layout.UniformInset(unit.Dp(18)), func(gtx layout.Context) layout.Dimensions {
				l := material.Body2(a.theme, "No PCIe or integrated graphics adapters were detected on this machine.")
				l.Color = Palette.TextMuted
				return l.Layout(gtx)
			})
		})
		return items
	}

	for _, g := range rep.GPUs {
		gpu := g
		items = append(items, func(gtx layout.Context) layout.Dimensions {
			return a.layoutGPUCard(gtx, gpu)
		})
	}
	return items
}

func (a *App) layoutGPUCard(gtx layout.Context, g model.GPUDevice) layout.Dimensions {
	badgeTxt := "Integrated GPU"
	badgeFg := Palette.TextMuted
	badgeBg := Palette.SurfaceHover
	badgeBorder := Palette.Border

	switch {
	case g.VendorID == "":
		badgeTxt = "Virtual Adapter"
	case g.IsDiscrete && !g.IsPrimaryDisplay:
		badgeTxt = "Discrete · Passthrough Candidate"
		badgeFg = Palette.StatusGreen
		badgeBorder = withAlpha(Palette.StatusGreen, 0x55)
	case g.IsPrimaryDisplay && g.IsDiscrete:
		badgeTxt = "Discrete · Host Display"
		badgeFg = Palette.StatusAmber
		badgeBorder = withAlpha(Palette.StatusAmber, 0x55)
	case g.IsPrimaryDisplay:
		badgeTxt = "Integrated · Host Display"
	case g.IsDiscrete:
		badgeTxt = "Discrete GPU"
	}

	var metaParts []string
	if g.VRAMDisplay != "" {
		metaParts = append(metaParts, g.VRAMDisplay)
	}
	if g.KernelDriver != "" {
		drv := "Driver: " + strings.ReplaceAll(g.KernelDriver, "-", "_")
		if g.DriverVersion != "" {
			drv += " (" + g.DriverVersion + ")"
		}
		metaParts = append(metaParts, drv)
	} else {
		if g.WDDMVersion != "" {
			metaParts = append(metaParts, g.WDDMVersion)
		}
		if g.DriverVersion != "" {
			metaParts = append(metaParts, "Driver "+g.DriverVersion)
		}
	}
	if len(g.AttachedDisplays) > 0 {
		var dispStrs []string
		for _, d := range g.AttachedDisplays {
			s := d.Name + " (" + d.Port
			if d.Resolution != "" {
				s += " · " + d.Resolution
			}
			s += " · " + d.Status + ")"
			dispStrs = append(dispStrs, s)
		}
		metaParts = append(metaParts, "Monitor: "+strings.Join(dispStrs, ", "))
	} else if len(g.ConnectedOutputs) > 0 {
		metaParts = append(metaParts, "Active Output: "+strings.Join(g.ConnectedOutputs, ", "))
	}
	if len(g.ExternalPorts) > 0 {
		metaParts = append(metaParts, "Wired Ports: "+strings.Join(g.ExternalPorts, ", "))
	}
	meta := strings.Join(metaParts, " · ")

	var pciParts []string
	if g.VendorID != "" {
		pciParts = append(pciParts, fmt.Sprintf("PCI %s:%s", strings.ToLower(g.VendorID), strings.ToLower(g.DeviceID)))
	}
	if g.LocationPath != "" {
		pciParts = append(pciParts, "Slot "+g.LocationPath)
	}
	if len(g.CompanionDevices) > 0 {
		pciParts = append(pciParts, "Companion "+strings.Join(g.CompanionDevices, ", "))
	}
	pci := strings.Join(pciParts, " · ")
	if pci == "" {
		pci = "Software / Virtual Display Device"
	}

	readinessCol := func(gtx layout.Context, chk model.PassthroughCheck) layout.Dimensions {
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				l := material.Body2(a.theme, chk.Label)
				l.TextSize = unit.Sp(11)
				l.Color = Palette.TextMuted
				return l.Layout(gtx)
			}),
			layout.Rigid(layout.Spacer{Height: unit.Dp(3)}.Layout),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return statusLabel(gtx, a.theme, chk.Status, statusColor(chk.Status))
			}),
			layout.Rigid(layout.Spacer{Height: unit.Dp(3)}.Layout),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				l := material.Body2(a.theme, chk.Reason)
				l.TextSize = unit.Sp(11)
				l.Color = Palette.TextDim
				return l.Layout(gtx)
			}),
		)
	}

	checks := g.Readiness.Checks
	if len(checks) == 0 && g.Readiness.GPUPStatus != "" {
		checks = []model.PassthroughCheck{
			{Label: "Hyper V GPU P", Status: strings.ReplaceAll(g.Readiness.GPUPStatus, "-", " "), Reason: g.Readiness.GPUPReason},
			{Label: "Hyper V DDA", Status: g.Readiness.DDAStatus, Reason: g.Readiness.DDAReason},
			{Label: "WSL 2 GPU", Status: g.Readiness.WSL2Status, Reason: g.Readiness.WSL2Reason},
		}
	}

	var checkFlex []layout.FlexChild
	for i, c := range checks {
		chk := c
		if i > 0 {
			checkFlex = append(checkFlex, layout.Rigid(layout.Spacer{Width: unit.Dp(16)}.Layout))
		}
		checkFlex = append(checkFlex, layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
			return readinessCol(gtx, chk)
		}))
	}

	cleanName := strings.ReplaceAll(g.Name, "-", " ")

	return panel(gtx, layout.UniformInset(unit.Dp(16)), func(gtx layout.Context) layout.Dimensions {
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						return iconBox(gtx, assets.IconForGPUVendor(g.VendorKey), unit.Dp(52))
					}),
					layout.Rigid(layout.Spacer{Width: unit.Dp(14)}.Layout),
					layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
						return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
							layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
									layout.Rigid(func(gtx layout.Context) layout.Dimensions {
										l := material.H6(a.theme, cleanName)
										l.TextSize = unit.Sp(15)
										l.Font.Weight = font.Bold
										l.Color = Palette.TextPrimary
										return l.Layout(gtx)
									}),
									layout.Rigid(layout.Spacer{Width: unit.Dp(10)}.Layout),
									layout.Rigid(func(gtx layout.Context) layout.Dimensions {
										return pillBadge(gtx, a.theme, badgeTxt, badgeFg, badgeBg, badgeBorder)
									}),
								)
							}),
							layout.Rigid(layout.Spacer{Height: unit.Dp(3)}.Layout),
							layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								l := material.Body2(a.theme, meta)
								l.TextSize = unit.Sp(11.5)
								l.Color = Palette.TextBody
								return l.Layout(gtx)
							}),
							layout.Rigid(layout.Spacer{Height: unit.Dp(2)}.Layout),
							layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								l := material.Body2(a.theme, pci)
								l.TextSize = unit.Sp(10.5)
								l.Color = Palette.TextDim
								return l.Layout(gtx)
							}),
						)
					}),
				)
			}),
			layout.Rigid(layout.Spacer{Height: unit.Dp(12)}.Layout),
			layout.Rigid(divider),
			layout.Rigid(layout.Spacer{Height: unit.Dp(10)}.Layout),
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return layout.Flex{Axis: layout.Horizontal}.Layout(gtx, checkFlex...)
			}),
		)
	})
}

func (a *App) vmsSections(rep *model.SystemReport) []layout.Widget {
	var items []layout.Widget
	isLinux := strings.EqualFold(rep.Host.OS, "linux")

	allVMs := make([]model.VirtualMachine, 0, len(rep.Type1VMs)+len(rep.OtherVMs))
	allVMs = append(allVMs, rep.Type1VMs...)
	allVMs = append(allVMs, rep.OtherVMs...)

	if len(a.vmRowClicks) < len(allVMs) {
		extra := make([]widget.Clickable, len(allVMs)-len(a.vmRowClicks))
		a.vmRowClicks = append(a.vmRowClicks, extra...)
	}
	if len(a.vmExpandAnim) < len(allVMs) {
		extra := make([]float32, len(allVMs)-len(a.vmExpandAnim))
		a.vmExpandAnim = append(a.vmExpandAnim, extra...)
	}
	if a.selectedVM >= len(allVMs) {
		a.selectedVM = -1
	}

	items = append(items, func(gtx layout.Context) layout.Dimensions {
		return sectionHeading(gtx, a.theme, fmt.Sprintf("Virtual Machines (%d)", len(allVMs)))
	})

	// Single-open animated accordion VM list
	items = append(items, func(gtx layout.Context) layout.Dimensions {
		a.stepVMAnimations(gtx, len(allVMs))
		return panel(gtx, layout.Inset{Top: unit.Dp(4), Bottom: unit.Dp(4), Left: unit.Dp(8), Right: unit.Dp(8)}, func(gtx layout.Context) layout.Dimensions {
			if len(allVMs) == 0 {
				return layout.Inset{Top: unit.Dp(14), Bottom: unit.Dp(14), Left: unit.Dp(8), Right: unit.Dp(8)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
					msg := "No Virt Manager, QEMU/KVM, Libvirt, Proxmox, or VirtualBox virtual machines detected on this host."
					if !isLinux {
						msg = "No Hyper V, WSL 2, VMware, or VirtualBox virtual machines found."
						if !rep.Host.IsElevated {
							msg += " Run as Administrator to enumerate Hyper V VMs."
						}
					}
					l := material.Body2(a.theme, msg)
					l.Color = Palette.TextMuted
					return l.Layout(gtx)
				})
			}

			var rows []layout.FlexChild
			for i, vm := range allVMs {
				idx := i
				v := vm
				selected := idx == a.selectedVM
				anim := a.vmExpandAnim[idx]
				if idx > 0 {
					rows = append(rows, layout.Rigid(divider))
				}
				rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return a.layoutVMRow(gtx, v, &a.vmRowClicks[idx], selected, anim)
				}))
			}
			return layout.Flex{Axis: layout.Vertical}.Layout(gtx, rows...)
		})
	})

	// Only display WSL 2 Runtime card on Windows when WSL is installed
	if !isLinux && rep.WSL.Installed {
		items = append(items, func(gtx layout.Context) layout.Dimensions {
			return sectionHeading(gtx, a.theme, "WSL 2 Runtime")
		})
		items = append(items, func(gtx layout.Context) layout.Dimensions {
			return panel(gtx, layout.UniformInset(unit.Dp(14)), func(gtx layout.Context) layout.Dimensions {
				status := "Needs Active Hypervisor"
				dot := Palette.StatusAmber
				if rep.WSL.GPUReady {
					status = "GPU Ready (/dev/dxg)"
					dot = Palette.StatusGreen
				}
				detail := rep.WSL.Notes
				if rep.WSL.KernelVersion != "" {
					detail = fmt.Sprintf("Kernel %s · WSLg %s · %s", rep.WSL.KernelVersion, rep.WSL.WSLgVersion, rep.WSL.Notes)
				}
				return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						return iconBox(gtx, assets.IconWSL, unit.Dp(36))
					}),
					layout.Rigid(layout.Spacer{Width: unit.Dp(12)}.Layout),
					layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
						return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
							layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								l := material.Body1(a.theme, "Windows Subsystem for Linux 2")
								l.TextSize = unit.Sp(13)
								l.Font.Weight = font.SemiBold
								l.Color = Palette.TextPrimary
								return l.Layout(gtx)
							}),
							layout.Rigid(layout.Spacer{Height: unit.Dp(2)}.Layout),
							layout.Rigid(func(gtx layout.Context) layout.Dimensions {
								l := material.Body2(a.theme, detail)
								l.TextSize = unit.Sp(11)
								l.Color = Palette.TextMuted
								return l.Layout(gtx)
							}),
						)
					}),
					layout.Rigid(layout.Spacer{Width: unit.Dp(14)}.Layout),
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						return statusLabel(gtx, a.theme, status, dot)
					}),
				)
			})
		})
	}

	return items
}

func (a *App) stepVMAnimations(gtx layout.Context, count int) {
	const animDuration = 200 * time.Millisecond
	now := gtx.Now
	if now.IsZero() {
		now = time.Now()
	}
	var dt float32
	if !a.vmLastAnim.IsZero() {
		elapsed := now.Sub(a.vmLastAnim)
		if elapsed > 50*time.Millisecond {
			elapsed = 50 * time.Millisecond
		}
		if elapsed > 0 {
			dt = float32(elapsed) / float32(animDuration)
		}
	}

	animating := false
	for i := count; i < len(a.vmExpandAnim); i++ {
		a.vmExpandAnim[i] = 0
	}
	for i := 0; i < count && i < len(a.vmExpandAnim); i++ {
		target := float32(0)
		if i == a.selectedVM {
			target = 1
		}
		cur := a.vmExpandAnim[i]
		if cur == target {
			continue
		}
		step := dt
		if step == 0 {
			if a.vmLastAnim.IsZero() {
				// First frame of a new transition: schedule next frame immediately
				animating = true
				continue
			}
			// Fallback step if frame clock didn't advance (e.g. headless render)
			step = float32(16*time.Millisecond) / float32(animDuration)
		}
		if cur < target {
			cur += step
			if cur > target {
				cur = target
			}
		} else {
			cur -= step
			if cur < target {
				cur = target
			}
		}
		a.vmExpandAnim[i] = cur
		if cur != target {
			animating = true
		}
	}

	if animating {
		a.vmLastAnim = now
		gtx.Execute(op.InvalidateCmd{})
	} else {
		a.vmLastAnim = time.Time{}
	}
}

func (a *App) layoutVMRow(gtx layout.Context, vm model.VirtualMachine, clk *widget.Clickable, selected bool, anim float32) layout.Dimensions {
	dot := Palette.StatusNeutral
	if strings.EqualFold(vm.State, "Running") {
		dot = Palette.StatusGreen
	}
	var parts []string
	parts = append(parts, strings.ReplaceAll(vm.Hypervisor, "-", " "))
	if vm.VCPUs > 0 {
		parts = append(parts, fmt.Sprintf("%d vCPUs", vm.VCPUs))
	}
	if vm.MemoryMB > 0 {
		parts = append(parts, formatVMMemory(vm.MemoryMB))
	}
	if vm.Firmware != "" {
		parts = append(parts, vm.Firmware)
	}
	if vm.GPUAttachmentMode != "" && vm.GPUAttachmentMode != "None" {
		parts = append(parts, "GPU: "+strings.ReplaceAll(vm.GPUAttachmentMode, "-", " "))
	}
	meta := strings.Join(parts, " · ")

	bg := color.NRGBA{}
	border := color.NRGBA{}
	if selected {
		bg = Palette.SurfaceHover
		border = Palette.BorderStrong
	} else if clk.Hovered() {
		bg = withAlpha(Palette.SurfaceHover, 0x99)
	}

	chevron := ">"
	if selected {
		chevron = "v"
	}

	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return clk.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
				return flatBox(gtx, bg, border, unit.Dp(6), layout.Inset{Top: unit.Dp(10), Bottom: unit.Dp(10), Left: unit.Dp(10), Right: unit.Dp(10)}, func(gtx layout.Context) layout.Dimensions {
					return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
						layout.Rigid(func(gtx layout.Context) layout.Dimensions {
							return iconBox(gtx, assets.IconForHypervisor(vm.HypervisorID), unit.Dp(36))
						}),
						layout.Rigid(layout.Spacer{Width: unit.Dp(12)}.Layout),
						layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
							return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
								layout.Rigid(func(gtx layout.Context) layout.Dimensions {
									l := material.Body1(a.theme, strings.ReplaceAll(vm.Name, "-", " "))
									l.TextSize = unit.Sp(13)
									l.Font.Weight = font.SemiBold
									l.Color = Palette.TextPrimary
									return l.Layout(gtx)
								}),
								layout.Rigid(layout.Spacer{Height: unit.Dp(2)}.Layout),
								layout.Rigid(func(gtx layout.Context) layout.Dimensions {
									l := material.Body2(a.theme, meta)
									l.TextSize = unit.Sp(11)
									l.Color = Palette.TextMuted
									return l.Layout(gtx)
								}),
							)
						}),
						layout.Rigid(layout.Spacer{Width: unit.Dp(14)}.Layout),
						layout.Rigid(func(gtx layout.Context) layout.Dimensions {
							return statusLabel(gtx, a.theme, vm.State, dot)
						}),
						layout.Rigid(layout.Spacer{Width: unit.Dp(14)}.Layout),
						layout.Rigid(func(gtx layout.Context) layout.Dimensions {
							l := material.Body2(a.theme, chevron)
							l.TextSize = unit.Sp(12)
							l.Font.Weight = font.Bold
							l.Color = Palette.TextMuted
							return l.Layout(gtx)
						}),
					)
				})
			})
		}),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			if anim <= 0.001 {
				return layout.Dimensions{}
			}
			// Ease-out cubic curve for smooth drop-down expansion & collapse
			inv := 1 - anim
			ease := 1 - inv*inv*inv

			macro := op.Record(gtx.Ops)
			dims := a.layoutVMInlineDetails(gtx, vm)
			call := macro.Stop()

			visibleH := int(float32(dims.Size.Y) * ease)
			if visibleH <= 0 {
				return layout.Dimensions{}
			}
			stack := clip.Rect{Max: image.Pt(dims.Size.X, visibleH)}.Push(gtx.Ops)
			call.Add(gtx.Ops)
			stack.Pop()
			return layout.Dimensions{Size: image.Pt(dims.Size.X, visibleH)}
		}),
	)
}

func (a *App) layoutVMInlineDetails(gtx layout.Context, vm model.VirtualMachine) layout.Dimensions {
	vcpuVal := "Unknown"
	if vm.VCPUs > 0 {
		vcpuVal = fmt.Sprintf("%d vCPUs", vm.VCPUs)
		if vm.CPUModel != "" {
			vcpuVal += " (" + vm.CPUModel + ")"
		}
	}
	memVal := "Unknown"
	if vm.MemoryMB > 0 {
		memVal = formatVMMemory(vm.MemoryMB)
	}
	fwVal := vm.Firmware
	if vm.Machine != "" {
		if fwVal != "" {
			fwVal += " · " + vm.Machine
		} else {
			fwVal = vm.Machine
		}
	}
	if fwVal == "" {
		fwVal = vm.Type
	}

	gpuVal := vm.GPUAttachmentMode
	if gpuVal == "" {
		gpuVal = "None"
	}
	gpuCol := Palette.TextPrimary
	if vm.GPUAttached {
		gpuCol = Palette.StatusGreen
	}

	connParts := []string{}
	if vm.ConnectionURI != "" {
		connParts = append(connParts, vm.ConnectionURI)
	}
	if vm.Arch != "" {
		connParts = append(connParts, vm.Arch)
	}
	if vm.Autostart {
		connParts = append(connParts, "Autostart On")
	} else {
		connParts = append(connParts, "Autostart Off")
	}

	detailRow := func(label, val string) layout.FlexChild {
		return layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return layout.Inset{Top: unit.Dp(6)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
				return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Start}.Layout(gtx,
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						cGtx := gtx
						cGtx.Constraints.Min.X = gtx.Dp(unit.Dp(170))
						cGtx.Constraints.Max.X = gtx.Dp(unit.Dp(170))
						l := material.Body2(a.theme, label)
						l.TextSize = unit.Sp(11)
						l.Color = Palette.TextMuted
						return l.Layout(cGtx)
					}),
					layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
						l := material.Body2(a.theme, val)
						l.TextSize = unit.Sp(11.5)
						l.Color = Palette.TextBody
						return l.Layout(gtx)
					}),
				)
			})
		})
	}

	return layout.Inset{Top: unit.Dp(6), Bottom: unit.Dp(10), Left: unit.Dp(10), Right: unit.Dp(10)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
		return flatBox(gtx, Palette.Canvas, Palette.Border, unit.Dp(6), layout.UniformInset(unit.Dp(14)), func(gtx layout.Context) layout.Dimensions {
			children := []layout.FlexChild{
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return layout.Flex{Axis: layout.Horizontal}.Layout(gtx,
						layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
							return kvBlock(gtx, a.theme, "vCPUs & Model", vcpuVal, Palette.TextPrimary)
						}),
						layout.Rigid(layout.Spacer{Width: unit.Dp(14)}.Layout),
						layout.Flexed(0.85, func(gtx layout.Context) layout.Dimensions {
							return kvBlock(gtx, a.theme, "Memory", memVal, Palette.TextPrimary)
						}),
						layout.Rigid(layout.Spacer{Width: unit.Dp(14)}.Layout),
						layout.Flexed(1.1, func(gtx layout.Context) layout.Dimensions {
							return kvBlock(gtx, a.theme, "Firmware & Machine", fwVal, Palette.TextPrimary)
						}),
						layout.Rigid(layout.Spacer{Width: unit.Dp(14)}.Layout),
						layout.Flexed(1.1, func(gtx layout.Context) layout.Dimensions {
							return kvBlock(gtx, a.theme, "GPU / Display", gpuVal, gpuCol)
						}),
					)
				}),
				layout.Rigid(layout.Spacer{Height: unit.Dp(10)}.Layout),
				layout.Rigid(divider),
				layout.Rigid(layout.Spacer{Height: unit.Dp(4)}.Layout),
			}

			if len(connParts) > 0 {
				children = append(children, detailRow("Connection & Boot", strings.Join(connParts, " · ")))
			}

			disksVal := "None"
			if len(vm.Disks) > 0 {
				disksVal = strings.Join(vm.Disks, "\n")
			}
			children = append(children, detailRow("Storage Disks", disksVal))

			netsVal := "None"
			if len(vm.Networks) > 0 {
				netsVal = strings.Join(vm.Networks, ", ")
			}
			children = append(children, detailRow("Network Interfaces", netsVal))

			pciVal := "None attached (no VFIO hostdev in XML)"
			if len(vm.PCIDevices) > 0 {
				pciVal = strings.Join(vm.PCIDevices, ", ")
			}
			children = append(children, detailRow("PCIe Passthrough", pciVal))

			if vm.ID != "" {
				children = append(children, detailRow("VM UUID", vm.ID))
			}
			if vm.Notes != "" {
				children = append(children, detailRow("Notes", vm.Notes))
			}

			return layout.Flex{Axis: layout.Vertical}.Layout(gtx, children...)
		})
	})
}

func formatVMMemory(mb uint64) string {
	if mb >= 1024 && mb%1024 == 0 {
		return fmt.Sprintf("%d GB (%d MB)", mb/1024, mb)
	}
	if mb >= 1024 {
		return fmt.Sprintf("%.1f GB (%d MB)", float64(mb)/1024.0, mb)
	}
	return fmt.Sprintf("%d MB", mb)
}
