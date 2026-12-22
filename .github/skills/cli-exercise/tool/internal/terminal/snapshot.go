package terminal

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/cli/cli/v2/cli-exercise/internal/recording"
	tuitest "github.com/microsoft/tui-test/bindings/go"
)

var ansiPalette = [...]string{
	"#000000", "#800000", "#008000", "#808000", "#000080", "#800080", "#008080", "#c0c0c0",
	"#808080", "#ff0000", "#00ff00", "#ffff00", "#0000ff", "#ff00ff", "#00ffff", "#ffffff",
}

func indexedColor(index uint8) string {
	if index < 16 {
		return ansiPalette[index]
	}
	if index >= 232 {
		value := 8 + 10*int(index-232)
		return fmt.Sprintf("#%02x%02x%02x", value, value, value)
	}
	levels := [...]int{0, 95, 135, 175, 215, 255}
	value := int(index - 16)
	return fmt.Sprintf("#%02x%02x%02x", levels[value/36], levels[value/6%6], levels[value%6])
}

func terminalColors(launch LaunchOptions) tuitest.Colors {
	return tuitest.Colors{
		Foreground: launch.Foreground, Background: launch.Background,
		Black: ansiPalette[0], Red: ansiPalette[1], Green: ansiPalette[2], Yellow: ansiPalette[3],
		Blue: ansiPalette[4], Magenta: ansiPalette[5], Cyan: ansiPalette[6], White: ansiPalette[7],
		BrightBlack: ansiPalette[8], BrightRed: ansiPalette[9], BrightGreen: ansiPalette[10], BrightYellow: ansiPalette[11],
		BrightBlue: ansiPalette[12], BrightMagenta: ansiPalette[13], BrightCyan: ansiPalette[14], BrightWhite: ansiPalette[15],
	}
}

func terminalData(state tuitest.State, cells []tuitest.Cell) (recording.TerminalData, error) {
	data := recording.TerminalData{
		Columns: int(state.Cols), Rows: int(state.Rows), Cursor: []int{int(state.Cursor.X), int(state.Cursor.Y)},
		CursorVisible: &state.Cursor.Visible, CursorStyle: state.Cursor.Shape,
		Offset: new(int), TotalLines: new(int(state.Rows)),
		AlternateScreen: state.Modes["alternate_screen"], MouseMode: state.MouseMode,
		Lines: make([]recording.Line, state.Rows),
	}
	if len(cells) != data.Columns*data.Rows {
		return data, fmt.Errorf("tui-test returned an incomplete cell grid")
	}
	color := func(value tuitest.Color, fallback string) (string, error) {
		if value == "default" {
			return fallback, nil
		}
		if strings.HasPrefix(string(value), "#") && len(value) == 7 {
			if _, err := strconv.ParseUint(string(value[1:]), 16, 24); err == nil {
				return string(value), nil
			}
		}
		if index, err := strconv.ParseUint(string(value), 10, 8); err == nil {
			// GetColors reports palette overrides, not unchanged profile entries.
			if resolved, ok := state.Colors.Palette[uint8(index)]; ok {
				return resolved, nil
			}
			return indexedColor(uint8(index)), nil
		}
		return "", fmt.Errorf("tui-test returned an unresolved cell color")
	}
	for row := range data.Rows {
		line := &data.Lines[row]
		line.Spans = []recording.Span{}
		for column := 0; column < data.Columns; column++ {
			cell := cells[row*data.Columns+column]
			if int(cell.X) != column || int(cell.Y) != row || cell.Char == "" {
				return data, fmt.Errorf("tui-test returned invalid cell coordinates or continuation")
			}
			width := 1
			if column+1 < data.Columns && cells[row*data.Columns+column+1].Char == "" {
				width = 2
			}
			fg, err := color(cell.FG, state.Colors.Foreground)
			if err != nil {
				return data, err
			}
			bg, err := color(cell.BG, state.Colors.Background)
			if err != nil {
				return data, err
			}
			flags := 0
			for index, enabled := range []bool{cell.Bold, cell.Italic, cell.Underline, cell.Strike, cell.Inverse, cell.Dim} {
				if enabled {
					flags |= 1 << index
				}
			}
			span := recording.Span{Text: cell.Char, Width: &width, Flags: flags, FG: fg, BG: bg,
				Hidden: cell.Invisible, Link: cell.Link}
			last := len(line.Spans) - 1
			if last >= 0 {
				previous := &line.Spans[last]
				if previous.Flags == span.Flags && previous.FG == span.FG && previous.BG == span.BG &&
					previous.Hidden == span.Hidden && previous.Link == span.Link {
					previous.Text += span.Text
					*previous.Width += width
					column += width - 1
					continue
				}
			}
			line.Spans = append(line.Spans, span)
			column += width - 1
		}
	}
	return data, nil
}
