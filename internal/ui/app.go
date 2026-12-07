package ui

import (
	"context"
	"errors"
	"fmt"
	"image/color"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"gioui.org/app"
	"gioui.org/font"
	"gioui.org/layout"
	"gioui.org/op"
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

	tab        activeTab
	scrollList widget.List
	btnRefresh widget.Clickable
	btnExport  widget.Clickable
	btnTabOver widget.Clickable
	btnTabGPUs widget.Clickable
	btnTabVMs  widget.Clickable
}

// NewApp creates the native Gio application controller.
func NewApp(w *app.Window) *App {
	a := &App{
		window:  w,
		theme:   newDarkTheme(),
		loading: true,
		tab:     tabOverview,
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
		a.scrollList.Position = layout.Position{}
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
						layout.Rigid(layout.Spacer{Width: unit.Dp(14)}.Layout),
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
	if len(g.ConnectedOutputs) > 0 {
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

	items = append(items, func(gtx layout.Context) layout.Dimensions {
		return sectionHeading(gtx, a.theme, "Virtual Machines")
	})

	items = append(items, func(gtx layout.Context) layout.Dimensions {
		return panel(gtx, layout.Inset{Top: unit.Dp(4), Bottom: unit.Dp(4), Left: unit.Dp(16), Right: unit.Dp(16)}, func(gtx layout.Context) layout.Dimensions {
			if len(allVMs) == 0 {
				return layout.Inset{Top: unit.Dp(14), Bottom: unit.Dp(14)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
					msg := "No QEMU/KVM, Libvirt, Proxmox, or VirtualBox virtual machines detected on this host."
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
				v := vm
				if i > 0 {
					rows = append(rows, layout.Rigid(divider))
				}
				rows = append(rows, layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return a.layoutVMRow(gtx, v)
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

func (a *App) layoutVMRow(gtx layout.Context, vm model.VirtualMachine) layout.Dimensions {
	dot := Palette.StatusNeutral
	if strings.EqualFold(vm.State, "Running") {
		dot = Palette.StatusGreen
	}
	meta := fmt.Sprintf("%s · %s", strings.ReplaceAll(vm.Hypervisor, "-", " "), strings.ReplaceAll(vm.Type, "-", " "))
	if vm.MemoryMB > 0 {
		meta += fmt.Sprintf(" · %d MB RAM", vm.MemoryMB)
	}
	if vm.GPUAttachmentMode != "" && vm.GPUAttachmentMode != "None" {
		meta += " · GPU: " + strings.ReplaceAll(vm.GPUAttachmentMode, "-", " ")
	}

	return layout.Inset{Top: unit.Dp(11), Bottom: unit.Dp(11)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
		return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return iconBox(gtx, assets.IconForHypervisor(vm.HypervisorID), unit.Dp(36))
			}),
			layout.Rigid(layout.Spacer{Width: unit.Dp(12)}.Layout),
			layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
				return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						l := material.Body1(a.theme, vm.Name)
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
		)
	})
}
