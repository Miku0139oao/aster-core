package provider

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync"

	P "github.com/Miku0139oao/aster-core/constant/provider"

	"github.com/klauspost/compress/zstd"
)

var mrsEncoderPool = sync.Pool{
	New: func() any {
		enc, err := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1))
		if err != nil {
			return nil
		}
		return enc
	},
}

func acquireMRSEncoder(w io.Writer) (*zstd.Encoder, error) {
	enc, _ := mrsEncoderPool.Get().(*zstd.Encoder)
	if enc == nil {
		return zstd.NewWriter(w, zstd.WithEncoderConcurrency(1))
	}
	enc.Reset(w)
	return enc, nil
}

func releaseMRSEncoder(encoder *zstd.Encoder, errp *error) {
	if encoder == nil {
		return
	}
	if closeErr := encoder.Close(); *errp == nil {
		*errp = closeErr
	}
	encoder.Reset(nil)
	mrsEncoderPool.Put(encoder)
}

// ConvertToMrs converts the rules in buf to MRS, or to text when format is
// MrsRule. Behaviors MRS cannot store return ErrInvalidFormat. w may have
// received a part of the result when an error is returned.
func ConvertToMrs(buf []byte, behavior P.RuleBehavior, format P.RuleFormat, w io.Writer) (err error) {
	strategy, ok := newStrategy(behavior, nil).(mrsRuleStrategy)
	if !ok {
		return ErrInvalidFormat
	}
	if _, err = rulesParse(buf, strategy, format); err != nil {
		return err
	}
	if strategy.Count() == 0 {
		return errors.New("empty rule")
	}
	if format == P.MrsRule { // export to TextRule
		strategy.DumpMrs(func(key string) bool {
			_, err = fmt.Fprintln(w, key)
			return err == nil
		})
		return err
	}

	encoder, err := acquireMRSEncoder(w)
	if err != nil {
		return err
	}
	defer releaseMRSEncoder(encoder, &err)

	var hdr [mrsHeaderSize]byte
	copy(hdr[:4], MrsMagicBytes[:])
	hdr[4] = behavior.Byte()
	binary.BigEndian.PutUint64(hdr[5:13], uint64(strategy.Count()))
	if _, err = encoder.Write(hdr[:]); err != nil {
		return err
	}
	return strategy.WriteMrs(encoder)
}
