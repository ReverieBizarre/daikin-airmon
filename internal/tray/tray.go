package tray

// State holds live status displayed in the tray tooltip and context menu.
type State struct {
	ColorKey   string // "green" | "amber" | "red" | "gray"
	Tooltip    string
	StatusLine string
}

// Callbacks connects tray actions back to the running application.
type Callbacks struct {
	DashboardURL string
	OnFlush      func()
	OnSync       func()
	OnQuit       func()
}

// Controller updates the tray icon/tooltip and stops it cleanly.
type Controller interface {
	Update(State)
	Stop()
}
