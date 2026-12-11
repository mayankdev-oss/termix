package tui

import "github.com/charmbracelet/lipgloss"

type theme struct {
	header      lipgloss.Style
	badgeOnline lipgloss.Style
	badgeWarn   lipgloss.Style
	box         lipgloss.Style
	title       lipgloss.Style
	subtitle    lipgloss.Style
	errorText   lipgloss.Style
	hint        lipgloss.Style
	timestamp   lipgloss.Style
	selfUser    lipgloss.Style
	otherUser   lipgloss.Style
	divider     lipgloss.Style
	tabActive   lipgloss.Style
	tabInactive lipgloss.Style
}

func defaultTheme() theme {
	return theme{
		header: lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("252")).
			Background(lipgloss.Color("236")).
			Padding(0, 1),
		badgeOnline: lipgloss.NewStyle().
			Foreground(lipgloss.Color("42")).
			Bold(true),
		badgeWarn: lipgloss.NewStyle().
			Foreground(lipgloss.Color("214")).
			Bold(true),
		box: lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(lipgloss.Color("63")).
			Padding(1, 2),
		title: lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("86")),
		subtitle: lipgloss.NewStyle().
			Foreground(lipgloss.Color("245")),
		errorText: lipgloss.NewStyle().
			Foreground(lipgloss.Color("196")).
			Bold(true),
		hint: lipgloss.NewStyle().
			Foreground(lipgloss.Color("244")),
		timestamp: lipgloss.NewStyle().
			Foreground(lipgloss.Color("242")),
		selfUser: lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("86")),
		otherUser: lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("111")),
		divider: lipgloss.NewStyle().
			Foreground(lipgloss.Color("238")),
		tabActive: lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("232")).
			Background(lipgloss.Color("86")).
			Padding(0, 1),
		tabInactive: lipgloss.NewStyle().
			Foreground(lipgloss.Color("245")).
			Padding(0, 1),
	}
}
