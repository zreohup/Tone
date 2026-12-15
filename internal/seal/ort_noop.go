//go:build !cgo || windows

package seal

import "errors"

type ortSession struct{}

func newORTMemorySession(_ string, _ []byte, _ int, _, _ string) (*ortSession, error) {
	return nil, errors.New("seal: cgo dynamic onnxruntime unavailable on this target")
}

func (s *ortSession) runFloat32(_ []float32, _ []int64, _ []float32) error {
	return errors.New("seal: cgo dynamic onnxruntime unavailable on this target")
}

func (s *ortSession) close() {}
