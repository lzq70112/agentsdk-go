//go:build !windows

package guard

func runtime_windows() bool { return false }

func shortPathWindows(path string) (string, error) {
	return "", ErrShortPathUnsupported
}
