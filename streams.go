package mtf

import (
	"fmt"
	"io"
)

// maxMetadataStreamSize caps metadata stream allocations to guard against
// corrupt descriptors that report absurd lengths.
const maxMetadataStreamSize = 64 << 20 // 64 MiB

// maxCatalogStreamSize is the upper bound for Media Based Catalog streams
// (TFDD/FDD2/TSMP/MAP2) attached to an ESET. Unlike per-file metadata streams,
// a catalog enumerates every object in the data set and legitimately reaches
// hundreds of megabytes on large Backup Exec archives; it is read only once,
// at end-of-set, so a higher cap is safe and necessary.
const maxCatalogStreamSize = 4 << 30 // 4 GiB

// materializeStreams walks the data streams of the current descriptor block,
// collecting the metadata streams that matter for faithful extraction into h
// and locating the standard data stream (STAN). When STAN is reached the reader
// is positioned at its content and the function returns; h.Size and the
// stream-derived flags are populated. If no STAN is present (e.g. directory or
// volume entries) the walk consumes all streams up to the terminal padding
// stream (SPAD).
//
// For a sparse file the STAN header carries the STREAM_IS_SPARSE bit and a
// length of zero; the actual content is carried by one or more following SPAR
// streams (MTF spec section 6.2.1.7). Those are collected into h.SparseExtents
// and the logical size is computed from them.
func (r *Reader) materializeStreams(h *Header) error {
	for {
		switch r.streamType {
		case StreamSPAD:
			r.lastStream = true
			return nil
		case StreamNACL:
			if err := r.captureStream(&h.SecurityDescriptor); err != nil {
				return err
			}
		case StreamNTRP:
			var ntrpData []byte
			if err := r.captureStream(&ntrpData); err != nil {
				return err
			}
			parseReparsePoint(h, ntrpData)
		case StreamLINK:
			var linkData []byte
			if err := r.captureStream(&linkData); err != nil {
				return err
			}
			parseLinkStream(h, linkData)
		case StreamNTEA:
			if err := r.captureStream(&h.ExtendedAttributes); err != nil {
				return err
			}
		case StreamSPAR:
			var b []byte
			if err := r.captureStream(&b); err != nil {
				return err
			}
			if b != nil {
				h.SparseExtents = append(h.SparseExtents, parseSparseExtent(b))
			}
		case StreamSTAN:
			h.CompressionAlgorithm = r.streamCompAlgo
			h.EncryptionAlgorithm = r.streamEncAlgo
			h.Compressed = r.streamMediaAttr&StreamMediaCompressed != 0
			h.Encrypted = r.streamMediaAttr&StreamMediaEncrypted != 0
			h.StreamChecksum = r.streamChecksum
			// A sparse file is signalled by STREAM_IS_SPARSE on a STAN header
			// whose Stream Length is zero; its content is carried by following
			// SPAR streams (MTF spec section 6.2.1.7).
			if r.streamSysAttr&StreamFSSparse != 0 && r.streamLen == 0 {
				h.Sparse = true
				r.sparse = true
			} else if h.Compressed || h.Encrypted {
				// Stream data is wrapped in compression/encryption frame headers
				// (MTF spec 6.4/6.5). Decode lazily as the caller reads; the raw
				// stream length is what the frame reader must consume.
				r.inData = true
				r.dataRem = r.streamLen
				
				// If variable length, set to -1 and let it read as it goes
				rawLen := r.streamLen
				if r.streamMediaAttr&StreamMediaVariable != 0 {
					rawLen = -1
				}
				r.dec = newDecoder(r, h.Encrypted, h.Compressed, rawLen)
				// The logical (uncompressed) size is the descriptor's Displayable
				// Size for compressed/encrypted objects.
				if h.DisplayableSize != 0 {
					h.Size = int64(h.DisplayableSize)
				}
				return nil
			} else {
				r.inData = true
				r.dataRem = r.streamLen
				h.Size = r.streamLen
				return nil
			}
		default:
			// Any stream without a named field (NTOI, NTQU, CSUM, ADAT,
			// vendor-specific, ...) is preserved verbatim so no metadata is
			// lost. Compare StreamData.Type against the Stream* constants to
			// interpret it.
			if err := r.captureExtra(h); err != nil {
				return err
			}
		}
		if r.lastStream {
			return nil
		}
		if err := r.streamNext(); err != nil {
			return err
		}
	}
}

// finishSparse computes the logical (hole-filled) size of a sparse file from
// its collected extents. It is called after materializeStreams returns for a
// sparse entry.
func (r *Reader) finishSparse(h *Header) {
	for _, e := range h.SparseExtents {
		if end := e.Offset + int64(len(e.Data)); end > h.Size {
			h.Size = end
		}
	}
}

// captureStream reads the current stream's bytes into *dst unless the reader
// is in header-only mode, in which case the bytes are skipped (and *dst stays
// nil). dst is the address of the target Header field.
func (r *Reader) captureStream(dst *[]byte) error {
	if r.headerOnly {
		return r.skipCurrentStream()
	}
	b, err := r.readStreamBytes(r.streamLen)
	if err != nil {
		return err
	}
	*dst = b
	return nil
}

func (r *Reader) captureExtra(h *Header) error {
	if r.headerOnly || r.skipExtraStreams {
		return r.skipCurrentStream()
	}
	b, err := r.readStreamBytes(r.streamLen)
	if err != nil {
		return err
	}
	h.Streams = append(h.Streams, StreamData{Type: r.streamType, Data: b})
	return nil
}

// skipCurrentStream advances past the remaining bytes of the current stream
// without allocating or returning them.
func (r *Reader) skipCurrentStream() error {
	if rem := r.streamLen - r.streamDid; rem > 0 {
		if err := r.skipStreamData(rem); err != nil {
			return err
		}
		r.streamDid = r.streamLen
	}
	r.wrapFlbread()
	return nil
}

// readStreamBytes reads exactly n bytes of the current stream's data into a
// freshly allocated slice, advancing the stream and block accounting. Stream
// data flows continuously across logical-block boundaries (it is not capped to
// the FLB size), so this reads straight through. Metadata streams never span
// media, so no EOTM probing is performed. n is bounded by maxLen: per-file
// metadata streams use maxMetadataStreamSize; catalog streams use
// maxCatalogStreamSize via readCatalogStream.
func (r *Reader) readStreamBytes(n int64) ([]byte, error) {
	return r.readStreamBytesMax(n, maxMetadataStreamSize)
}

// readCatalogStream reads a Media Based Catalog stream (TFDD/FDD2/TSMP/MAP2)
// which legitimately reaches hundreds of megabytes on large archives. It uses
// the higher maxCatalogStreamSize bound.
func (r *Reader) readCatalogStream(n int64) ([]byte, error) {
	return r.readStreamBytesMax(n, maxCatalogStreamSize)
}

func (r *Reader) readStreamBytesMax(n, maxLen int64) ([]byte, error) {
	if n < 0 || n > maxLen {
		return nil, fmt.Errorf("stream data length %d out of range (abspos=%d streamType=%d flbread=%d)", n, r.abspos, r.streamType, r.flbread)
	}
	buf := make([]byte, n)
	nr, err := r.readFull(buf)
	if nr > 0 {
		r.flbread += uint32(nr)
		r.abspos += int64(nr)
		r.streamDid += int64(nr)
	}
	r.wrapFlbread()
	return buf[:nr], err
}

// parseSparseExtent parses one SPAR stream's data into a SparseExtent. A SPAR
// stream begins with an 8-byte Sparse Frame Header holding the logical offset
// of the following data (MTF spec, Structure 17); the remainder is the
// non-hole byte content at that offset.
func parseSparseExtent(b []byte) SparseExtent {
	if len(b) < 8 {
		return SparseExtent{Data: append([]byte(nil), b...)}
	}
	return SparseExtent{
		Offset: int64(u64(b, 0)),
		Data:   append([]byte(nil), b[8:]...),
	}
}

// readSparse reconstructs the logical content of a sparse file into p: it
// zero-fills the holes between extents and copies each extent's data at its
// offset. extents are emitted in offset order.
func (r *Reader) readSparse(p []byte) (int, error) {
	total := 0
	extents := r.cur.SparseExtents
	for total < len(p) {
		if r.sparseIdx >= len(extents) {
			return total, io.EOF
		}
		ext := extents[r.sparseIdx]

		if r.sparseCursor < ext.Offset {
			n := min(int(ext.Offset-r.sparseCursor), len(p)-total)
			clearZero(p[total : total+n])
			total += n
			r.sparseCursor += int64(n)
			continue
		}

		avail := int64(len(ext.Data)) - r.sparsePos
		if avail > 0 {
			n := min(int(avail), len(p)-total)
			copy(p[total:total+n], ext.Data[r.sparsePos:int(r.sparsePos)+n])
			total += n
			r.sparsePos += int64(n)
			r.sparseCursor += int64(n)
		}
		if r.sparsePos >= int64(len(ext.Data)) {
			r.sparseIdx++
			r.sparsePos = 0
		}
	}
	return total, nil
}

func clearZero(b []byte) {
	for i := range b {
		b[i] = 0
	}
}
