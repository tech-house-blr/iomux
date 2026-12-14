package main

import (
	"log"
	"os"

	"gioui.org/app"
	"gioui.org/unit"

	"github.com/tech-house-blr/iomux/internal/ui"
)

func main() {
	go func() {
		w := new(app.Window)
		w.Option(
			app.Title("IOMux Control Center"),
			app.Size(unit.Dp(1240), unit.Dp(860)),
			app.MinSize(unit.Dp(960), unit.Dp(640)),
		)

		application := ui.NewApp(w)
		if err := application.Run(); err != nil {
			log.Println(err)
			os.Exit(1)
		}
		os.Exit(0)
	}()
	app.Main()
}
