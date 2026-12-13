// Copyright (C) MongoDB, Inc. 2014-present.
//
// Licensed under the Apache License, Version 2.0 (the "License"); you may
// not use this file except in compliance with the License. You may obtain
// a copy of the License at http://www.apache.org/licenses/LICENSE-2.0

//go:build unit

package db

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestBufferlessBSONSource(t *testing.T) {
	var testValues = []bson.M{
		{"_": bson.Binary{Subtype: 0x80, Data: []byte("apples")}},
		{"_": bson.Binary{Subtype: 0x80, Data: []byte("bananas")}},
		{"_": bson.Binary{Subtype: 0x80, Data: []byte("cherries")}},
	}

	writeBuf := bytes.NewBuffer(make([]byte, 0, 1024))
	for _, tv := range testValues {
		data, err := bson.Marshal(&tv)
		require.NoError(t, err)
		_, err = writeBuf.Write(data)
		require.NoError(t, err)
	}

	// Now, parse that buffer.
	bsonSource := NewDecodedBSONSource(NewBufferlessBSONSource(io.NopCloser(writeBuf)))
	docs := []bson.M{}
	count := 0
	doc := &bson.M{}
	for bsonSource.Next(doc) {
		count++
		docs = append(docs, *doc)
		doc = &bson.M{}
	}
	require.NoError(t, bsonSource.Err())
	assert.Equal(t, len(testValues), count)
	assert.Equal(t, testValues, docs)
}

type chunkedReader struct {
	data        []byte
	off         int
	maxChunk    int
	eofWithData bool
	finalErr    error
}

func (r *chunkedReader) Read(p []byte) (int, error) {
	if r.off >= len(r.data) {
		if r.finalErr != nil {
			return 0, r.finalErr
		}
		return 0, io.EOF
	}
	n := min(len(p), len(r.data)-r.off, r.maxChunk)
	copy(p[:n], r.data[r.off:r.off+n])
	r.off += n
	if r.off >= len(r.data) && r.eofWithData {
		if r.finalErr != nil {
			return n, r.finalErr
		}
		return n, io.EOF
	}
	return n, nil
}

func (r *chunkedReader) Close() error { return nil }

func TestBufferedBSONSourceEdgeCases(t *testing.T) {
	marshalDoc := func(t *testing.T, v any) []byte {
		t.Helper()
		b, err := bson.Marshal(v)
		require.NoError(t, err)
		return b
	}

	t.Run("empty stream returns nil without error", func(t *testing.T) {
		src := NewBSONSource(io.NopCloser(bytes.NewReader(nil)))
		assert.Nil(t, src.LoadNext())
		assert.NoError(t, src.Err())
	})

	t.Run("spanning default buffer and growing for large doc", func(t *testing.T) {
		small := marshalDoc(t, bson.D{{"k", "small"}})
		large := marshalDoc(
			t,
			bson.D{{"payload", bytes.Repeat([]byte("z"), defaultBSONSourceBufSize+1024)}},
		)

		var stream bytes.Buffer
		expected := make([][]byte, 0, 2000)
		// Write enough small docs to cross multiple 128 KiB refills, then a large doc, then a small doc.
		for range 1500 {
			stream.Write(small)
			expected = append(expected, small)
		}
		stream.Write(large)
		expected = append(expected, large)
		stream.Write(small)
		expected = append(expected, small)

		// Read in awkward prime-sized chunks to split doc headers and bodies across Read calls.
		r := &chunkedReader{data: stream.Bytes(), maxChunk: 997, eofWithData: true}
		src := NewBSONSource(r)

		got := 0
		for {
			doc := src.LoadNext()
			if doc == nil {
				break
			}
			require.Less(t, got, len(expected))
			assert.Equal(t, expected[got], doc, "doc %d bytes match", got)
			got++
		}
		require.NoError(t, src.Err())
		assert.Equal(t, len(expected), got)
	})

	t.Run("single-byte reads preserve doc boundaries", func(t *testing.T) {
		doc1 := marshalDoc(t, bson.D{{"a", int32(1)}})
		doc2 := marshalDoc(t, bson.D{{"b", "hello"}})
		r := &chunkedReader{data: append(append([]byte{}, doc1...), doc2...), maxChunk: 1}
		src := NewBSONSource(r)

		assert.Equal(t, doc1, append([]byte{}, src.LoadNext()...))
		assert.Equal(t, doc2, append([]byte{}, src.LoadNext()...))
		assert.Nil(t, src.LoadNext())
		assert.NoError(t, src.Err())
	})

	t.Run("trailing partial header returns ErrUnexpectedEOF", func(t *testing.T) {
		doc := marshalDoc(t, bson.D{{"a", int32(1)}})
		src := NewBSONSource(io.NopCloser(bytes.NewReader(append(doc, 0x05, 0x00))))
		assert.Equal(t, doc, append([]byte{}, src.LoadNext()...))
		assert.Nil(t, src.LoadNext())
		assert.ErrorIs(t, src.Err(), io.ErrUnexpectedEOF)
	})

	t.Run("header with no body returns invalid bson EOF error", func(t *testing.T) {
		hdr := make([]byte, 4)
		binary.LittleEndian.PutUint32(hdr, 20)
		src := NewBSONSource(io.NopCloser(bytes.NewReader(hdr)))
		assert.Nil(t, src.LoadNext())
		require.Error(t, src.Err())
		assert.Contains(t, src.Err().Error(), "invalid bson")
	})

	t.Run("truncated body returns ErrUnexpectedEOF", func(t *testing.T) {
		doc := marshalDoc(t, bson.D{{"a", "truncated-body-payload"}})
		src := NewBSONSource(io.NopCloser(bytes.NewReader(doc[:len(doc)-3])))
		assert.Nil(t, src.LoadNext())
		assert.ErrorIs(t, src.Err(), io.ErrUnexpectedEOF)
	})

	t.Run("size less than 5 fails", func(t *testing.T) {
		bad := []byte{4, 0, 0, 0, 0}
		src := NewBSONSource(io.NopCloser(bytes.NewReader(bad)))
		assert.Nil(t, src.LoadNext())
		require.Error(t, src.Err())
		assert.Contains(t, src.Err().Error(), "less than 5 bytes")
	})

	t.Run("size exceeding MaxBSONSize fails", func(t *testing.T) {
		doc := marshalDoc(t, bson.D{{"a", "too-big"}})
		src := NewBSONSource(io.NopCloser(bytes.NewReader(doc)))
		src.SetMaxBSONSize(uint32(len(doc) - 1))
		assert.Nil(t, src.LoadNext())
		require.Error(t, src.Err())
		assert.Contains(t, src.Err().Error(), "larger than maximum")
	})

	t.Run("read error after valid doc yields doc then error", func(t *testing.T) {
		doc := marshalDoc(t, bson.D{{"a", int32(42)}})
		wantErr := errors.New("boom")
		r := &chunkedReader{data: doc, maxChunk: len(doc), eofWithData: true, finalErr: wantErr}
		src := NewBSONSource(r)

		assert.Equal(t, doc, append([]byte{}, src.LoadNext()...))
		assert.NoError(t, src.Err())
		assert.Nil(t, src.LoadNext())
		assert.ErrorIs(t, src.Err(), wantErr)
	})
}
