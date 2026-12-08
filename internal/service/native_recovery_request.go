package service

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"io"
)

// Larger envelopes can contain valid media plus text/schema/JSON overhead.
// Keep those losslessly compressed within the existing retention budget;
// ordinary requests keep the original zero-copy path. Decompress only when
// recovery actually needs the record, never on a normal successful tool turn.
const nativeRecoveryRequestExpandedLimit = 16 << 20

func (s *nativeSession) keepRecoveryRequest(raw json.RawMessage) {
	s.recoveryRequest, s.recoveryRequestPacked = nil, nil
	s.recoveryRequestOmitted = len(raw) > nativeRecoveryRequestExpandedLimit
	if s.recoveryRequestOmitted {
		return
	}
	if len(raw) <= nativeRecoveryRequestLimit {
		s.recoveryRequest = raw
		return
	}
	var packed bytes.Buffer
	w, _ := gzip.NewWriterLevel(&packed, gzip.BestSpeed)
	_, err := w.Write(raw)
	closeErr := w.Close()
	if err != nil || closeErr != nil || packed.Len() > nativeRecoveryRequestLimit {
		s.recoveryRequestOmitted = true
		return
	}
	s.recoveryRequestPacked = packed.Bytes()
}

func (s *nativeSession) recoveryRequestJSON() (json.RawMessage, error) {
	if s.recoveryRequestOmitted {
		return nil, errors.New("recovery_request_limit")
	}
	if len(s.recoveryRequestPacked) == 0 {
		return s.recoveryRequest, nil
	}
	r, err := gzip.NewReader(bytes.NewReader(s.recoveryRequestPacked))
	if err != nil {
		return nil, errors.New("recovery_request_invalid")
	}
	defer r.Close()
	raw, err := io.ReadAll(io.LimitReader(r, nativeRecoveryRequestExpandedLimit+1))
	if err != nil || !json.Valid(raw) {
		return nil, errors.New("recovery_request_invalid")
	}
	if len(raw) > nativeRecoveryRequestExpandedLimit {
		return nil, errors.New("recovery_request_limit")
	}
	return raw, nil
}
