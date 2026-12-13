package hosts

import "errors"

type HostErrorKind string

const (
	HostErrorTransient HostErrorKind = "transient"
	HostErrorTerminal  HostErrorKind = "terminal"
)

type HostErrorCode string

const (
	HostErrorKeyHeldElsewhere HostErrorCode = "key-held-elsewhere"
)

type HostError struct {
	Kind    HostErrorKind
	Code    HostErrorCode
	Message string
	Err     error
}

func (e *HostError) Error() string {
	return e.Message
}

func (e *HostError) Unwrap() error {
	return e.Err
}

func NewHostError(kind HostErrorKind, message string) *HostError {
	return &HostError{Kind: kind, Message: message}
}

func NewHostErrorWithCode(kind HostErrorKind, code HostErrorCode, message string, cause error) *HostError {
	return &HostError{Kind: kind, Code: code, Message: message, Err: cause}
}

func GetHostErrorKind(err error) HostErrorKind {
	var he *HostError
	if errors.As(err, &he) {
		return he.Kind
	}
	return HostErrorTransient
}

func HostErrorKindForStatus(status int) HostErrorKind {
	if status == 429 || status >= 500 {
		return HostErrorTransient
	}
	if status >= 400 {
		return HostErrorTerminal
	}
	return HostErrorTransient
}
