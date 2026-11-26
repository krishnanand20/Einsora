//go:build !linux && !darwin

package identityfiles

import "errors"

func Directory(string) (string, error) {
	return "", errors.New("agent identity storage is unsupported on this OS")
}
func Read(string) ([]byte, error) {
	return nil, errors.New("agent identity storage is unsupported on this OS")
}
func Write(string, []byte, bool) error {
	return errors.New("agent identity storage is unsupported on this OS")
}
