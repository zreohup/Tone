//go:build !cgo || windows

package seal

import (
	"errors"
	"unsafe"
)

const (
	ortElemTypeFloat32 = 1
	ortElemTypeInt64   = 7
)

type ortTensorIn struct {
	Name     string
	ElemType int
	Data     unsafe.Pointer
	ByteLen  int
	Shape    []int64
}

type ortTensorOut struct {
	Name    string
	Data    unsafe.Pointer
	ByteLen int
}

type ortSession struct{}

func newORTMemorySession(_ string, _ []byte, _ int) (*ortSession, error) {
	return nil, errors.New("seal: cgo dynamic onnxruntime unavailable on this target")
}

func (s *ortSession) runTensors(_ []ortTensorIn, _ []ortTensorOut) error {
	return errors.New("seal: cgo dynamic onnxruntime unavailable on this target")
}

func (s *ortSession) runFloat32(_ string, _ []float32, _ []int64, _ string, _ []float32) error {
	return errors.New("seal: cgo dynamic onnxruntime unavailable on this target")
}

func (s *ortSession) close() {}
