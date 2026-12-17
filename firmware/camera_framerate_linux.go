package main

import (
	"errors"
	"os"
	"syscall"
	"unsafe"
)

// V4L2 streamparm is a type plus 200 bytes of parameters. This camera uses
// VIDEO_CAPTURE_MPLANE (9). G_PARM / S_PARM return the accepted frame period.
// https://www.kernel.org/doc/html/latest/userspace-api/media/v4l/vidioc-g-parm.html
func configureCaptureFrameRate(fps int) (float64, error) {
	camera, err := os.OpenFile("/dev/video0", os.O_RDWR|syscall.O_NONBLOCK, 0)
	if err != nil {
		return 0, err
	}
	defer camera.Close()
	parameters := struct {
		Type uint32
		Data [50]uint32
	}{Type: 9}
	const getParameters = 0xc0cc5615
	const setParameters = 0xc0cc5616
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, camera.Fd(), getParameters,
		uintptr(unsafe.Pointer(&parameters)))
	if errno != 0 {
		return 0, errno
	}
	if parameters.Data[0]&0x1000 == 0 {
		return 0, errors.New("capture frame-rate control unsupported")
	}
	parameters.Data[2] = 1
	parameters.Data[3] = uint32(fps)
	_, _, errno = syscall.Syscall(syscall.SYS_IOCTL, camera.Fd(), setParameters,
		uintptr(unsafe.Pointer(&parameters)))
	if errno != 0 {
		return 0, errno
	}
	_, _, errno = syscall.Syscall(syscall.SYS_IOCTL, camera.Fd(), getParameters,
		uintptr(unsafe.Pointer(&parameters)))
	if errno != 0 {
		return 0, errno
	}
	if parameters.Data[2] == 0 {
		return 0, errors.New("capture returned an invalid frame period")
	}
	return float64(parameters.Data[3]) / float64(parameters.Data[2]), nil
}
