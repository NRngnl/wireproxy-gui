package tui

import "charm.land/lipgloss/v2"

var (
	colorError = lipgloss.Color("#ff3b30")

	titleStyle = lipgloss.NewStyle().
			Bold(true).
			Padding(0, 1)

	borderStyle = lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder())

	sidebarStyle     = borderStyle
	detailStyle      = borderStyle
	logViewportStyle = borderStyle

	errorBannerStyle = lipgloss.NewStyle().
				Bold(true).
				Foreground(lipgloss.Color("#ffffff")).
				Background(colorError).
				Padding(0, 1)

	toastStyle = errorBannerStyle

	emptyStateStyle = lipgloss.NewStyle().
			Padding(1, 2).
			Foreground(lipgloss.Color("240"))

	selectedItemStyle = lipgloss.NewStyle().
				Bold(true).
				Foreground(lipgloss.Color("#ffffff"))

	detailLabelStyle = lipgloss.NewStyle().
				Bold(true)
)
