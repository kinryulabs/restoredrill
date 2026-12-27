package check

import (
	"bufio"
	"encoding/binary"
	"errors"
	"io"
	"os"
)

// walLosesData reports whether a write-ahead log is damaged before its last commit.
// SQLite reads a log up to the first frame that does not add up and ignores the rest
// without an error, so its integrity check is content with a database that lost rows.
//
// Frames of the present generation carry the salts in the log's header, and follow each
// other without a gap; behind them are leftovers with other salts. A commit with the
// right salts behind a break has therefore been lost. A log that merely ends in a
// half-written frame is what every crash leaves, and is fine.
func walLosesData(file string) (bool, error) {
	f, err := os.Open(file)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer f.Close()
	rd := bufio.NewReaderSize(f, 1<<20)
	head := make([]byte, 32)
	if _, err := io.ReadFull(rd, head); err != nil {
		return false, ignoreEnd(err) // empty, or cut before any data
	}
	big := binary.BigEndian
	magic, size := big.Uint32(head), big.Uint32(head[8:])
	if size == 1 {
		size = 65536
	}
	if size < 512 || size > 65536 || size&(size-1) != 0 {
		return true, nil
	}
	var order binary.ByteOrder = binary.LittleEndian
	if magic&1 != 0 {
		order = big
	}
	var a, b uint32
	sum := func(p []byte) {
		for i := 0; i+8 <= len(p); i += 8 {
			a += order.Uint32(p[i:]) + b
			b += order.Uint32(p[i+4:]) + a
		}
	}
	sum(head[:24])
	broken := magic&^1 != 0x377f0682 || a != big.Uint32(head[24:]) || b != big.Uint32(head[28:])
	frame := make([]byte, 24+size)
	for {
		if _, err := io.ReadFull(rd, frame); err != nil {
			return false, ignoreEnd(err)
		}
		ours := string(frame[8:16]) == string(head[16:24])
		if broken {
			if ours && big.Uint32(frame[4:]) != 0 {
				return true, nil
			}
			continue
		}
		sum(frame[:8])
		sum(frame[24:])
		broken = !ours || a != big.Uint32(frame[16:]) || b != big.Uint32(frame[20:])
	}
}

func ignoreEnd(err error) error {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return nil
	}
	return err
}
