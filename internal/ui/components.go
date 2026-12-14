package ui

import (
	"image"
	"image/color"

	"gioui.org/font"
	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/op/clip"
	"gioui.org/op/paint"
	"gioui.org/unit"
	"gioui.org/widget"
	"gioui.org/widget/material"

	"github.com/tech-house-blr/iomux/internal/assets"
)

func fillBackground(gtx layout.Context, c color.NRGBA) {
	paint.FillShape(gtx.Ops, c, clip.Rect{Max: gtx.Constraints.Max}.Op())
}

func clampRadius(size image.Point, r int) int {
	if r <= 0 || size.X <= 0 || size.Y <= 0 {
		return 0
	}
	maxR := size.X / 2
	if size.Y/2 < maxR {
		maxR = size.Y / 2
	}
	if r > maxR {
		return maxR
	}
	return r
}

// panel renders a simple flat neutral-dark container with a subtle 1px border.
func panel(gtx layout.Context, padding layout.Inset, w layout.Widget) layout.Dimensions {
	return flatBox(gtx, Palette.Surface, Palette.Border, unit.Dp(8), padding, w)
}

func flatBox(gtx layout.Context, bg, border color.NRGBA, radius unit.Dp, padding layout.Inset, w layout.Widget) layout.Dimensions {
	macro := op.Record(gtx.Ops)
	dims := padding.Layout(gtx, w)
	call := macro.Stop()

	if dims.Size.X <= 0 || dims.Size.Y <= 0 {
		return dims
	}

	rr := clampRadius(dims.Size, gtx.Dp(radius))
	rrect := clip.UniformRRect(image.Rectangle{Max: dims.Size}, rr)
	paint.FillShape(gtx.Ops, bg, rrect.Op(gtx.Ops))

	if border.A > 0 {
		paint.FillShape(gtx.Ops, border, clip.Stroke{
			Path:  rrect.Path(gtx.Ops),
			Width: 1,
		}.Op())
	}

	call.Add(gtx.Ops)
	return dims
}

func divider(gtx layout.Context) layout.Dimensions {
	h := gtx.Dp(unit.Dp(1))
	if h < 1 {
		h = 1
	}
	sz := image.Pt(gtx.Constraints.Max.X, h)
	paint.FillShape(gtx.Ops, Palette.Divider, clip.Rect{Max: sz}.Op())
	return layout.Dimensions{Size: sz}
}

func iconBox(gtx layout.Context, key assets.IconKey, size unit.Dp) layout.Dimensions {
	px := gtx.Dp(size)
	rr := clampRadius(image.Pt(px, px), gtx.Dp(unit.Dp(8)))
	rrect := clip.UniformRRect(image.Rectangle{Max: image.Pt(px, px)}, rr)

	stack := rrect.Push(gtx.Ops)
	paint.ColorOp{Color: Palette.SurfaceHover}.Add(gtx.Ops)
	paint.PaintOp{}.Add(gtx.Ops)
	if imgOp, ok := assets.ImageOp(key); ok {
		imgGtx := gtx
		imgGtx.Constraints = layout.Exact(image.Pt(px, px))
		widget.Image{
			Src:      imgOp,
			Fit:      widget.Contain,
			Position: layout.Center,
		}.Layout(imgGtx)
	}
	stack.Pop()

	paint.FillShape(gtx.Ops, Palette.Border, clip.Stroke{
		Path:  rrect.Path(gtx.Ops),
		Width: 1,
	}.Op())
	return layout.Dimensions{Size: image.Pt(px, px)}
}

// statusLabel draws a crisp 7dp colored dot next to a simple status string.
func statusLabel(gtx layout.Context, th *material.Theme, text string, dotColor color.NRGBA) layout.Dimensions {
	return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			d := gtx.Dp(unit.Dp(7))
			if d < 5 {
				d = 5
			}
			rrect := clip.UniformRRect(image.Rectangle{Max: image.Pt(d, d)}, d/2)
			paint.FillShape(gtx.Ops, dotColor, rrect.Op(gtx.Ops))
			return layout.Dimensions{Size: image.Pt(d, d)}
		}),
		layout.Rigid(layout.Spacer{Width: unit.Dp(7)}.Layout),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			l := material.Body2(th, text)
			l.TextSize = unit.Sp(12.5)
			l.Font.Weight = font.SemiBold
			l.Color = dotColor
			l.MaxLines = 1
			return l.Layout(gtx)
		}),
	)
}

func flatButton(gtx layout.Context, th *material.Theme, btn *widget.Clickable, label string, primary bool) layout.Dimensions {
	bg := Palette.Surface
	fg := Palette.TextPrimary
	border := Palette.BorderStrong
	if primary {
		bg = Palette.TextPrimary
		fg = Palette.Canvas
		border = Palette.TextPrimary
	}
	if btn.Hovered() {
		if primary {
			bg = Palette.TextBody
		} else {
			bg = Palette.SurfaceHover
		}
	}

	bGtx := gtx
	bGtx.Constraints.Min = image.Point{}
	return btn.Layout(bGtx, func(gtx layout.Context) layout.Dimensions {
		return flatBox(gtx, bg, border, unit.Dp(6), layout.Inset{
			Top: unit.Dp(7), Bottom: unit.Dp(7), Left: unit.Dp(13), Right: unit.Dp(13),
		}, func(gtx layout.Context) layout.Dimensions {
			l := material.Body2(th, label)
			l.TextSize = unit.Sp(12.5)
			l.Font.Weight = font.SemiBold
			l.Color = fg
			l.MaxLines = 1
			return l.Layout(gtx)
		})
	})
}

func tabItem(gtx layout.Context, th *material.Theme, btn *widget.Clickable, label string, active bool) layout.Dimensions {
	fg := Palette.TextMuted
	if active {
		fg = Palette.TextPrimary
	} else if btn.Hovered() {
		fg = Palette.TextBody
	}

	bGtx := gtx
	bGtx.Constraints.Min = image.Point{}
	return btn.Layout(bGtx, func(gtx layout.Context) layout.Dimensions {
		macro := op.Record(gtx.Ops)
		dims := layout.Inset{Top: unit.Dp(8), Bottom: unit.Dp(10), Left: unit.Dp(4), Right: unit.Dp(4)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
			l := material.Body2(th, label)
			l.TextSize = unit.Sp(13.5)
			if active {
				l.Font.Weight = font.Bold
			} else {
				l.Font.Weight = font.Medium
			}
			l.Color = fg
			l.MaxLines = 1
			return l.Layout(gtx)
		})
		call := macro.Stop()
		call.Add(gtx.Ops)

		if active && dims.Size.X > 0 {
			barH := gtx.Dp(unit.Dp(2))
			if barH < 2 {
				barH = 2
			}
			bar := image.Rectangle{
				Min: image.Pt(0, dims.Size.Y-barH),
				Max: image.Pt(dims.Size.X, dims.Size.Y),
			}
			paint.FillShape(gtx.Ops, Palette.TextPrimary, clip.Rect(bar).Op())
		}
		return dims
	})
}

func kvBlock(gtx layout.Context, th *material.Theme, key, val string, valColor color.NRGBA) layout.Dimensions {
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			l := material.Body2(th, key)
			l.TextSize = unit.Sp(11)
			l.Color = Palette.TextMuted
			l.MaxLines = 1
			return l.Layout(gtx)
		}),
		layout.Rigid(layout.Spacer{Height: unit.Dp(3)}.Layout),
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			l := material.Body2(th, val)
			l.TextSize = unit.Sp(13)
			l.Font.Weight = font.SemiBold
			l.Color = valColor
			l.MaxLines = 1
			return l.Layout(gtx)
		}),
	)
}

// pillBadge renders a subtle rounded pill tag for roles like "Discrete GPU" or "Host Display".
func pillBadge(gtx layout.Context, th *material.Theme, text string, fg, bg, border color.NRGBA) layout.Dimensions {
	return flatBox(gtx, bg, border, unit.Dp(5), layout.Inset{
		Top: unit.Dp(2), Bottom: unit.Dp(2), Left: unit.Dp(8), Right: unit.Dp(8),
	}, func(gtx layout.Context) layout.Dimensions {
		l := material.Body2(th, text)
		l.TextSize = unit.Sp(11)
		l.Font.Weight = font.Medium
		l.Color = fg
		l.MaxLines = 1
		return l.Layout(gtx)
	})
}

func sectionHeading(gtx layout.Context, th *material.Theme, title string) layout.Dimensions {
	return layout.Inset{Top: unit.Dp(4), Bottom: unit.Dp(6)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
		l := material.Body1(th, title)
		l.TextSize = unit.Sp(13.5)
		l.Font.Weight = font.Bold
		l.Color = Palette.TextBody
		return l.Layout(gtx)
	})
}
