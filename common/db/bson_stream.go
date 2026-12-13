// Copyright (C) MongoDB, Inc. 2014-present.
//
// Licensed under the Apache License, Version 2.0 (the "License"); you may
// not use this file except in compliance with the License. You may obtain
// a copy of the License at http://www.apache.org/licenses/LICENSE-2.0

package db

import (
	"encoding/binary"
	"fmt"
	"io"

	"go.mongodb.org/mongo-driver/v2/bson"
)

const (
	// defaultBSONSourceBufSize is the initial read buffer for NewBSONSource. 128 KiB is
	// large enough to absorb 64 KiB archive demux chunks in a single Read without an eager
	// 16 MiB allocation per collection, and grows on demand up to MaxBSONSize.
	defaultBSONSourceBufSize = 128 * 1024

	maxConsecutiveEmptyReads = 100
)

// BSONSource reads documents from the underlying io.ReadCloser, Stream which
// wraps a stream of BSON documents.
type BSONSource struct {
	reusableBuf []byte
	readPos     int
	readEnd     int
	readEOF     bool
	readErr     error
	Stream      io.ReadCloser
	err         error
	MaxBSONSize uint32
}

// DecodedBSONSource reads documents from the underlying io.ReadCloser, Stream which
// wraps a stream of BSON documents.
type DecodedBSONSource struct {
	RawDocSource
	err error
}

// RawDocSource wraps basic functions for reading a BSON source file.
type RawDocSource interface {
	LoadNext() []byte
	Close() error
	Err() error
}

// NewBSONSource creates a BSONSource with a reusable I/O buffer.
func NewBSONSource(in io.ReadCloser) *BSONSource {
	return &BSONSource{
		reusableBuf: make([]byte, defaultBSONSourceBufSize),
		Stream:      in,
		MaxBSONSize: MaxBSONSize,
	}
}

// NewBufferlessBSONSource creates a BSONSource without a reusable I/O buffer.
func NewBufferlessBSONSource(in io.ReadCloser) *BSONSource {
	return &BSONSource{
		Stream:      in,
		MaxBSONSize: MaxBSONSize,
	}
}

// Close closes the BSONSource, rendering it unusable for I/O.
// It returns an error, if any.
func (bs *BSONSource) Close() error {
	return bs.Stream.Close()
}

func NewDecodedBSONSource(ds RawDocSource) *DecodedBSONSource {
	return &DecodedBSONSource{ds, nil}
}

// Err returns any error in the DecodedBSONSource or its RawDocSource.
func (dbs *DecodedBSONSource) Err() error {
	if dbs.err != nil {
		return dbs.err
	}
	return dbs.RawDocSource.Err()
}

// NextGBSON unmarshals the next BSON document into result using the official go driver. Returns true if no errors are
// encountered and false otherwise. This function does NOT zero out the result before writing to it.
func (dbs *DecodedBSONSource) Next(result any) bool {
	doc := dbs.LoadNext()
	if doc == nil {
		return false
	}
	if err := bson.Unmarshal(doc, result); err != nil {
		dbs.err = err
		return false
	}
	dbs.err = nil
	return true
}

// LoadNext reads and returns the next BSON document in the stream. If the
// BSONSource was created with NewBSONSource then each returned []byte will be
// a slice of a single reused I/O buffer. If the BSONSource was created with
// NewBufferlessBSONSource then each returned []byte will be individually
// allocated.
func (bs *BSONSource) LoadNext() []byte {
	if bs.reusableBuf == nil {
		return bs.loadNextBufferless()
	}

	avail := bs.readEnd - bs.readPos
	if avail >= 4 {
		bsonSize := binary.LittleEndian.Uint32(bs.reusableBuf[bs.readPos:])
		if bsonSize < 5 {
			bs.err = fmt.Errorf("invalid BSONSize: %v bytes is less than 5 bytes", bsonSize)
			return nil
		}
		if bsonSize > bs.MaxBSONSize {
			bs.err = fmt.Errorf(
				"invalid BSONSize: %v bytes is larger than maximum of %d bytes",
				bsonSize,
				bs.MaxBSONSize,
			)
			return nil
		}
		if avail >= int(bsonSize) {
			doc := bs.reusableBuf[bs.readPos : bs.readPos+int(bsonSize)]
			bs.readPos += int(bsonSize)
			bs.err = nil
			return doc
		}
		return bs.loadNextSlow(int(bsonSize))
	}

	return bs.loadNextSlow(0)
}

func (bs *BSONSource) loadNextSlow(bsonSize int) []byte {
	if bsonSize == 0 {
		if err := bs.fill(4); err != nil {
			if err == io.EOF {
				if bs.readEnd-bs.readPos == 0 {
					// we hit EOF right away, so we're at the end of the stream.
					bs.err = nil
				} else {
					bs.err = io.ErrUnexpectedEOF
				}
				return nil
			}
			bs.err = err
			return nil
		}

		size := binary.LittleEndian.Uint32(bs.reusableBuf[bs.readPos:])
		if size < 5 {
			bs.err = fmt.Errorf("invalid BSONSize: %v bytes is less than 5 bytes", size)
			return nil
		}
		if size > bs.MaxBSONSize {
			bs.err = fmt.Errorf(
				"invalid BSONSize: %v bytes is larger than maximum of %d bytes",
				size,
				bs.MaxBSONSize,
			)
			return nil
		}
		bsonSize = int(size)
	}

	if bs.readEnd-bs.readPos < bsonSize {
		if err := bs.fill(bsonSize); err != nil {
			if err == io.EOF {
				if bs.readEnd-bs.readPos == 4 {
					bs.err = fmt.Errorf("invalid bson: %v", err)
				} else {
					bs.err = io.ErrUnexpectedEOF
				}
				return nil
			}
			bs.err = err
			return nil
		}
	}

	doc := bs.reusableBuf[bs.readPos : bs.readPos+bsonSize]
	bs.readPos += bsonSize
	bs.err = nil
	return doc
}

func (bs *BSONSource) fill(minBytes int) error {
	avail := bs.readEnd - bs.readPos
	if avail == 0 {
		bs.readPos = 0
		bs.readEnd = 0
	} else if minBytes > len(bs.reusableBuf) {
		bigBuf := make([]byte, minBytes)
		copy(bigBuf, bs.reusableBuf[bs.readPos:bs.readEnd])
		bs.reusableBuf = bigBuf
		bs.readEnd = avail
		bs.readPos = 0
	} else if bs.readPos > 0 {
		copy(bs.reusableBuf, bs.reusableBuf[bs.readPos:bs.readEnd])
		bs.readEnd = avail
		bs.readPos = 0
	}

	emptyReads := 0
	for bs.readEnd-bs.readPos < minBytes {
		if bs.readEOF {
			return io.EOF
		}
		if bs.readErr != nil {
			err := bs.readErr
			bs.readErr = nil
			return err
		}
		n, err := bs.Stream.Read(bs.reusableBuf[bs.readEnd:])
		bs.readEnd += n
		if err != nil {
			if err == io.EOF {
				bs.readEOF = true
			} else {
				bs.readErr = err
			}
			if bs.readEnd-bs.readPos >= minBytes {
				return nil
			}
			if err == io.EOF {
				return io.EOF
			}
			bs.readErr = nil
			return err
		}
		if n == 0 {
			emptyReads++
			if emptyReads >= maxConsecutiveEmptyReads {
				return io.ErrNoProgress
			}
		} else {
			emptyReads = 0
		}
	}
	return nil
}

func (bs *BSONSource) loadNextBufferless() []byte {
	into := make([]byte, 4)
	// read the bson object size (a 4 byte integer)
	_, err := io.ReadAtLeast(bs.Stream, into[0:4], 4)
	if err != nil {
		if err != io.EOF {
			bs.err = err
			return nil
		}
		// we hit EOF right away, so we're at the end of the stream.
		bs.err = nil
		return nil
	}

	bsonSize := binary.LittleEndian.Uint32(into)

	// Verify that the size of the BSON object we are about to read can
	// actually fit into the buffer that was provided. If not, either the BSON is
	// invalid, or the buffer passed in is too small.
	// Verify that we do not have an invalid BSON document with size < 5.
	if bsonSize < 5 {
		bs.err = fmt.Errorf("invalid BSONSize: %v bytes is less than 5 bytes", bsonSize)
		return nil
	}

	if bsonSize > bs.MaxBSONSize {
		bs.err = fmt.Errorf(
			"invalid BSONSize: %v bytes is larger than maximum of %d bytes",
			bsonSize,
			bs.MaxBSONSize,
		)
		return nil
	}

	if int(bsonSize) > cap(into) {
		bigInto := make([]byte, bsonSize)
		copy(bigInto, into)
		into = bigInto
	}
	into = into[:int(bsonSize)]
	_, err = io.ReadAtLeast(bs.Stream, into[4:], int(bsonSize-4))
	if err != nil {
		if err != io.EOF {
			bs.err = err
			return nil
		}
		// this case means we hit EOF but read a partial document,
		// so there's a broken doc in the stream. Treat this as error.
		bs.err = fmt.Errorf("invalid bson: %v", err)
		return nil
	}

	bs.err = nil
	return into
}

func (bs *BSONSource) Err() error {
	return bs.err
}

func (bs *BSONSource) SetMaxBSONSize(size uint32) {
	bs.MaxBSONSize = size
}
