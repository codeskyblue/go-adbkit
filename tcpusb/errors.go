package tcpusb

import "errors"

var (
	// ErrServiceExists indicates a service with the given ID already exists
	ErrServiceExists = errors.New("service already exists")

	// ErrUnauthorized indicates the connection is not authorized
	ErrUnauthorized = errors.New("unauthorized")

	// ErrAuthFailed indicates authentication failed
	ErrAuthFailed = errors.New("authentication failed")

	// ErrLateTransport indicates transport was established too late
	ErrLateTransport = errors.New("late transport")

	// ErrDeviceUnavailable indicates the source device can no longer be
	// reached through the local adb server.
	ErrDeviceUnavailable = errors.New("device unavailable")
)
