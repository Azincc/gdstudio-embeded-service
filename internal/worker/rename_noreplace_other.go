//go:build !linux && !windows

package worker

func renameNoReplace(source, target string) error {
	return publishByLink(source, target)
}
