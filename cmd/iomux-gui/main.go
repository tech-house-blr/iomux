package main

import (
	"fmt"
	"log"
	"os"
	"path/filepath"

	"gioui.org/app"
	"gioui.org/unit"

	"github.com/tech-house-blr/iomux/internal/ui"
	"github.com/tech-house-blr/iomux/internal/updater"
	"github.com/tech-house-blr/iomux/internal/version"
)

func main() {
	for _, arg := range os.Args[1:] {
		if arg == "--self-test" {
			exe, err := os.Executable()
			if err != nil {
				os.Exit(2)
			}
			if resolved, rerr := filepath.EvalSymlinks(exe); rerr == nil {
				exe = resolved
			}
			sha, err := updater.FileSHA256(exe)
			if err != nil {
				os.Exit(3)
			}
			fmt.Println(updater.FormatSelfTestOutput(version.Current(), sha))
			os.Exit(0)
		}
	}

	startupVerify := updater.VerifyOrRollbackOnStartup()
	if startupVerify.Relaunched {
		os.Exit(0)
	}

	go func() {
		w := new(app.Window)
		w.Option(
			app.Title("IOMux "+version.Current()),
			app.Size(unit.Dp(1240), unit.Dp(860)),
			app.MinSize(unit.Dp(960), unit.Dp(640)),
		)

		application := ui.NewApp(w, startupVerify)
		if err := application.Run(); err != nil {
			log.Println(err)
			os.Exit(1)
		}
		os.Exit(0)
	}()
	app.Main()
}
