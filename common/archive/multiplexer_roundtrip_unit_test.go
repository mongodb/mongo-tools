// Copyright (C) MongoDB, Inc. 2014-present.
//
// Licensed under the Apache License, Version 2.0 (the "License"); you may
// not use this file except in compliance with the License. You may obtain
// a copy of the License at http://www.apache.org/licenses/LICENSE-2.0

//go:build unit

package archive

import (
	"bytes"
	"compress/gzip"
	"hash"
	"hash/crc32"
	"io"
	"os"
	"sync"
	"testing"

	"github.com/mongodb/mongo-tools/common/db"
	"github.com/mongodb/mongo-tools/common/intents"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
	"golang.org/x/sync/errgroup"
)

const testDocCount = 10000

var testIntents = []*intents.Intent{
	{
		ServerVersion: db.Version{7, 0, 0},
		DB:            "foo",
		C:             "bar",
		Location:      "foo.bar",
	},
	{
		ServerVersion: db.Version{7, 0, 0},
		DB:            "ding",
		C:             "bats",
		Location:      "ding.bats",
	},
	{
		ServerVersion: db.Version{7, 0, 0},
		DB:            "flim",
		C:             "flam.fooey",
		Location:      "flim.flam.fooey",
	},
	{
		ServerVersion: db.Version{7, 0, 0},
		DB:            "crow",
		C:             "bar",
		Location:      "crow.bar",
	},
}

type testDoc struct {
	Bar int
	Baz string
}

type closingBuffer struct {
	bytes.Buffer
}

func (*closingBuffer) Close() error {
	return nil
}

type testNotifier struct{}

func (n *testNotifier) Notify() {}

func TestBasicMux(t *testing.T) {
	var err error

	buf := &closingBuffer{bytes.Buffer{}}

	mux := NewMultiplexer(buf, new(testNotifier))
	muxIns := map[string]*MuxIn{}

	inChecksum := map[string]hash.Hash{}
	inLengths := map[string]*int{}
	outChecksum := map[string]hash.Hash{}
	outLengths := map[string]*int{}

	// To confirm that what we multiplex is the same as what we demultiplex, we
	// create input and output hashes for each namespace. After we finish
	// multiplexing and demultiplexing we will compare all of the CRCs for each
	// namespace
	errChan := make(chan error)
	makeIns(testIntents, mux, inChecksum, muxIns, inLengths, errChan)

	t.Run("document multiplexing", func(t *testing.T) {
		go mux.Run()

		for range testIntents {
			err := <-errChan
			require.NoError(t, err)
		}
		close(mux.Control)
		err = <-mux.Completed
		require.NoError(t, err)
	})

	t.Run("document demultiplexing", func(t *testing.T) {
		demux := &Demultiplexer{
			In:              buf,
			NamespaceStatus: declaredNamespaces(testIntents...),
		}
		demuxOuts := map[string]*RegularCollectionReceiver{}

		errChan := make(chan error)
		makeOuts(t, testIntents, demux, outChecksum, demuxOuts, outLengths, errChan)

		err := demux.Run()
		require.NoError(t, err)

		for range testIntents {
			err := <-errChan
			require.NoError(t, err)
		}
		for _, dbc := range testIntents {
			ns := dbc.Namespace()
			assert.Equal(t, *inLengths[ns], *outLengths[ns])
			inSum := inChecksum[ns].Sum([]byte{})
			outSum := outChecksum[ns].Sum([]byte{})
			assert.Equal(t, inSum, outSum)
		}
	})

}

func TestParallelMuxOverPipe(t *testing.T) {
	readPipe, writePipe, err := os.Pipe()
	require.NoError(t, err)

	mux := NewMultiplexer(writePipe, new(testNotifier))
	muxIns := map[string]*MuxIn{}

	demux := &Demultiplexer{
		In:              readPipe,
		NamespaceStatus: declaredNamespaces(testIntents...),
	}
	demuxOuts := map[string]*RegularCollectionReceiver{}

	inChecksum := map[string]hash.Hash{}
	inLengths := map[string]*int{}

	outChecksum := map[string]hash.Hash{}
	outLengths := map[string]*int{}

	writeErrChan := make(chan error)
	readErrChan := make(chan error)

	makeIns(testIntents, mux, inChecksum, muxIns, inLengths, writeErrChan)
	makeOuts(t, testIntents, demux, outChecksum, demuxOuts, outLengths, readErrChan)

	var eg errgroup.Group

	eg.Go(demux.Run)
	eg.Go(func() error {
		mux.Run()
		return nil
	})

	for range testIntents {
		err := <-writeErrChan
		require.NoError(t, err)
		err = <-readErrChan
		require.NoError(t, err)
	}
	close(mux.Control)
	muxErr := <-mux.Completed
	require.NoError(t, muxErr)

	for _, dbc := range testIntents {
		ns := dbc.Namespace()
		assert.Equal(t, *inLengths[ns], *outLengths[ns])
		inSum := inChecksum[ns].Sum([]byte{})
		outSum := outChecksum[ns].Sum([]byte{})
		assert.Equal(t, inSum, outSum)
	}

	demuxErr := eg.Wait()
	require.NoError(t, demuxErr)
}

func makeIns(
	testIntents []*intents.Intent,
	mux *Multiplexer,
	inChecksum map[string]hash.Hash,
	muxIns map[string]*MuxIn,
	inLengths map[string]*int,
	errCh chan<- error,
) {
	for index, dbc := range testIntents {
		ns := dbc.Namespace()
		sum := crc32.NewIEEE()
		muxIn := &MuxIn{Intent: dbc, Mux: mux}
		inLength := 0

		inChecksum[ns] = sum
		muxIns[ns] = muxIn
		inLengths[ns] = &inLength

		go func(index int) {
			err := muxIn.Open()
			if err != nil {
				errCh <- err
				return
			}
			staticBSONBuf := make([]byte, db.MaxBSONSize)
			for i := range testDocCount {
				bsonBytes, _ := bson.Marshal(testDoc{Bar: index * i, Baz: ns})
				bsonBuf := staticBSONBuf[:len(bsonBytes)]
				copy(bsonBuf, bsonBytes)
				_, err := muxIn.Write(bsonBuf)
				if err != nil {
					errCh <- err
					return
				}
				sum.Write(bsonBuf)
				inLength += len(bsonBuf)
			}
			err = muxIn.Close()
			errCh <- err
		}(index)
	}
}

func makeOuts(
	t *testing.T,
	testIntents []*intents.Intent,
	demux *Demultiplexer,
	outChecksum map[string]hash.Hash,
	demuxOuts map[string]*RegularCollectionReceiver,
	outLengths map[string]*int,
	errCh chan<- error,
) {
	for _, dbc := range testIntents {
		ns := dbc.Namespace()
		sum := crc32.NewIEEE()
		muxOut := &RegularCollectionReceiver{
			Intent: dbc,
			Demux:  demux,
			Origin: ns,
		}
		outLength := 0

		outChecksum[ns] = sum
		demuxOuts[ns] = muxOut
		outLengths[ns] = &outLength

		err := demuxOuts[ns].Open()
		require.NoError(t, err)

		go func() {
			bs := make([]byte, db.MaxBSONSize)
			var err error
			for {
				var length int
				length, err = muxOut.Read(bs)
				if err != nil {
					muxOut.Close()
					break
				}
				sum.Write(bs[:length])
				outLength += len(bs[:length])
			}
			if err == io.EOF {
				err = nil
			}
			errCh <- err
		}()
	}
}

func TestArchiveBatchAcrossLargeDocument(t *testing.T) {
	intent := testIntents[0]
	small, err := bson.Marshal(testDoc{Bar: 1})
	require.NoError(t, err)
	large, err := bson.Marshal(bson.M{"payload": make([]byte, 128*1024)})
	require.NoError(t, err)
	demux := &Demultiplexer{currentNamespace: intent.Namespace()}
	out := &RegularCollectionReceiver{Demux: demux, Origin: intent.Namespace()}
	require.NoError(t, out.Open())

	docs := [][]byte{small, small, large, small}
	var group errgroup.Group
	group.Go(func() error {
		defer out.End()
		for _, doc := range docs {
			if err := demux.BodyBSON(doc); err != nil {
				return err
			}
		}
		return demux.flushBatch()
	})
	defer out.Close()
	first := make([]byte, len(small)*2)
	n, err := out.Read(first)
	require.NoError(t, err)
	require.Equal(t, len(first), n, "small documents should share a handoff")
	require.Equal(t, bytes.Join(docs[:2], nil), first)
	source := db.NewBSONSource(out)
	require.Equal(t, large, source.LoadNext(), "large document should follow the batch intact")
	require.Equal(t, small, source.LoadNext(), "final partial batch should be delivered")
	require.NoError(t, source.Close())
	require.NoError(t, group.Wait())
}

func TestArchiveTruncatedBlockFlushesPendingBatch(t *testing.T) {
	intent := testIntents[0]
	header, err := bson.Marshal(NamespaceHeader{
		Database:   intent.DB,
		Collection: intent.C,
	})
	require.NoError(t, err)

	var docs [][]byte
	for i := range 5 {
		doc, err := bson.Marshal(testDoc{Bar: i, Baz: intent.Namespace()})
		require.NoError(t, err)
		docs = append(docs, doc)
	}

	buildBlock := func() []byte {
		var buf bytes.Buffer
		buf.Write(header)
		for _, doc := range docs {
			buf.Write(doc)
		}
		return buf.Bytes()
	}

	cases := []struct {
		name           string
		archiveBytes   []byte
		wantErrContain string
	}{
		{
			name:           "truncated mid-block before terminator",
			archiveBytes:   buildBlock(),
			wantErrContain: "ParserConsumer.BodyBSON()",
		},
		{
			name: "truncated partial document after complete docs",
			archiveBytes: func() []byte {
				b := buildBlock()
				return append(b, docs[0][:len(docs[0])/2]...)
			}(),
			wantErrContain: "read bson",
		},
		{
			name: "malformed next header after block terminator",
			archiveBytes: func() []byte {
				b := buildBlock()
				b = append(b, terminatorBytes...)
				// Invalid BSON size (1 byte) fails low-level header parsing before HeaderBSON.
				return append(b, 0x01, 0x00, 0x00, 0x00)
			}(),
			wantErrContain: "neither a valid bson length nor a archive terminator",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			demux := &Demultiplexer{
				In:              bytes.NewReader(tc.archiveBytes),
				NamespaceStatus: declaredNamespaces(intent),
			}
			out := &RegularCollectionReceiver{
				Intent: intent,
				Demux:  demux,
				Origin: intent.Namespace(),
			}
			out.TakeIOBuffer(make([]byte, db.MaxBSONSize))
			require.NoError(t, out.Open())

			var demuxErr error
			var wg sync.WaitGroup
			wg.Go(func() {
				demuxErr = demux.Run()
			})

			source := db.NewBSONSource(out)
			var got [][]byte
			for {
				doc := source.LoadNext()
				if doc == nil {
					break
				}
				got = append(got, bytes.Clone(doc))
			}
			require.NoError(t, source.Close())
			wg.Wait()

			require.Equal(
				t,
				docs,
				got,
				"complete buffered documents should be flushed before ending receiver",
			)
			require.ErrorContains(
				t,
				source.Err(),
				"archive io error",
				"receiver should report archive io error after delivering pending documents",
			)
			require.ErrorContains(
				t,
				demuxErr,
				tc.wantErrContain,
				"demux.Run should preserve the original parse error",
			)
		})
	}
}

func BenchmarkGzipArchiveRead(b *testing.B) {
	intent := testIntents[0]
	data := buildSingleIntentArchive(b, intent)
	var compressed bytes.Buffer
	writer := gzip.NewWriter(&compressed)
	_, err := writer.Write(data.Bytes())
	require.NoError(b, err)
	require.NoError(b, writer.Close())
	b.SetBytes(int64(data.Len()))
	buf := make([]byte, db.MaxBSONSize)
	for b.Loop() {
		reader, err := gzip.NewReader(bytes.NewReader(compressed.Bytes()))
		require.NoError(b, err)
		demux := &Demultiplexer{In: reader, NamespaceStatus: declaredNamespaces(intent)}
		out := &RegularCollectionReceiver{Demux: demux, Origin: intent.Namespace()}
		out.TakeIOBuffer(buf)
		require.NoError(b, out.Open())
		source := db.NewBSONSource(out)
		var group errgroup.Group
		group.Go(demux.Run)
		count := 0
		for source.LoadNext() != nil {
			count++
		}
		require.NoError(b, source.Close())
		require.NoError(b, group.Wait())
		require.NoError(b, source.Err())
		require.Equal(b, testDocCount, count)
		require.NoError(b, reader.Close())
	}
}

func buildSingleIntentArchive(t testing.TB, singleIntent *intents.Intent) *closingBuffer {
	var err error

	buf := &closingBuffer{bytes.Buffer{}}

	mux := NewMultiplexer(buf, new(testNotifier))
	muxIns := map[string]*MuxIn{}

	inChecksum := map[string]hash.Hash{}
	inLengths := map[string]*int{}
	errChan := make(chan error)

	makeIns([]*intents.Intent{singleIntent}, mux, inChecksum, muxIns, inLengths, errChan)

	go mux.Run()

	err = <-errChan
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	close(mux.Control)
	err = <-mux.Completed
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	return buf
}

func TestTOOLS1826(t *testing.T) {
	require := require.New(t)

	singleIntent := testIntents[0]

	demux := &Demultiplexer{
		In:              buildSingleIntentArchive(t, singleIntent),
		NamespaceStatus: declaredNamespaces(singleIntent),
	}

	muxOut := &RegularCollectionReceiver{
		Intent: singleIntent,
		Demux:  demux,
		Origin: singleIntent.Namespace(),
	}
	require.NoError(muxOut.Open())

	var demuxErr error
	wg := &sync.WaitGroup{}
	wg.Go(func() {
		demuxErr = demux.Run()
	})

	// Closing the receiver before reading shouldn't panic.
	muxOut.Close()

	wg.Wait()
	require.ErrorIs(demuxErr, errInterrupted)
}

func TestTOOLS2403(t *testing.T) {
	require := require.New(t)

	singleIntent := testIntents[0]

	demux := &Demultiplexer{
		In:              buildSingleIntentArchive(t, singleIntent),
		NamespaceStatus: declaredNamespaces(singleIntent),
	}

	muxOut := &RegularCollectionReceiver{
		Intent: singleIntent,
		Demux:  demux,
		Origin: singleIntent.Namespace(),
	}
	require.NoError(muxOut.Open())

	var demuxErr error
	wg := &sync.WaitGroup{}
	wg.Go(func() {
		demuxErr = demux.Run()
	})

	// Read all the documents, but don't read past into EOF.
	muxOut.TakeIOBuffer(make([]byte, db.MaxBSONSize))
	source := db.NewBSONSource(muxOut)
	for range testDocCount {
		require.NotNil(source.LoadNext(), "expected a complete BSON document")
	}
	require.NoError(source.Err())

	// Closing the intent before reading EOF should not deadlock.
	muxOut.Close()

	wg.Wait()
	require.NoError(demuxErr)

	return
}

func TestEOFHeaderForUnregisteredNamespace(t *testing.T) {
	demux := &Demultiplexer{NamespaceStatus: map[string]int{"declared.coll": NamespaceUnopened}}
	header, err := bson.Marshal(NamespaceHeader{
		Database:   "declared",
		Collection: "coll",
		EOF:        true,
	})
	require.NoError(t, err)

	require.NotPanics(t, func() {
		err = demux.HeaderBSON(header)
	}, "EOF header for an unregistered namespace should not panic")
	require.ErrorContains(
		t,
		err,
		"no demux consumer",
		"EOF header for an unregistered namespace should return an error",
	)
}

func TestHeaderForNamespaceNotInPrelude(t *testing.T) {
	demux := &Demultiplexer{NamespaceStatus: map[string]int{"declared.coll": NamespaceUnopened}}
	header, err := bson.Marshal(NamespaceHeader{
		Database:   "injected",
		Collection: "coll",
		EOF:        true,
	})
	require.NoError(t, err)

	require.ErrorContains(
		t,
		demux.HeaderBSON(header),
		"namespace not declared in archive prelude: injected.coll",
		"header for a namespace missing from the prelude should be rejected",
	)
}

func declaredNamespaces(ins ...*intents.Intent) map[string]int {
	status := make(map[string]int, len(ins))
	for _, intent := range ins {
		status[intent.Namespace()] = NamespaceUnopened
	}
	return status
}
