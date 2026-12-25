//go:build !windows

package winpkg

import (
	"context"
	"errors"
)

// New returns a provider without the Windows parts: Versions works, installs refuse.
func New(p Provider) *Provider { return &p }

var errNotWindows = errors.New("Windows services only")

// Services is pkgjobs.System on Windows; elsewhere every call fails.
type Services struct{}

func (Services) Available() error                                       { return errNotWindows }
func (Services) Launch(context.Context, string, string, []string) error { return errNotWindows }
func (Services) UnitState(context.Context, string) (bool, bool, error) {
	return false, false, errNotWindows
}
func (Services) UnitLog(context.Context, string) string          { return "" }
func (Services) RestartAgent(context.Context) error              { return errNotWindows }
func (Services) Control(context.Context, string, string) error   { return errNotWindows }
func (Services) EnableNow(context.Context, string) error         { return errNotWindows }
func (Services) DisableNow(context.Context, string) error        { return errNotWindows }
func (Services) UnitStatus(context.Context, string) (bool, bool) { return false, false }
