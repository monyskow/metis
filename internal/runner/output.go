package runner

import (
	"fmt"
	"time"

	"github.com/monyskow/metis/internal/lineout"
)

// sink serializes whole lines from concurrent scripts onto one writer.
type sink struct{ *lineout.Sink }

// logf writes a metis line with a timestamp.
func (s sink) logf(format string, args ...any) {
	_, _ = s.Write([]byte(time.Now().Format("15:04:05") + " metis: " + fmt.Sprintf(format, args...) + "\n"))
}
