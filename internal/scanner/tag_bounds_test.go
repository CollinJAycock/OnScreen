package scanner

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"runtime"
	"testing"
)

// dhowden/tag read a FLAC PICTURE block's (and an Ogg METADATA_BLOCK_PICTURE
// comment's) 4-byte data length and did make([]byte, dataLen) before reading
// a byte of it, so a ~60-byte audio file declaring 0xFFFFFFFF allocated 4 GiB
// on every scan slot that read it (three readers per file). The patched copy
// in third_party/tag bounds the read by the block / decoded comment instead.

// pictureBlock is a FLAC METADATA_BLOCK_PICTURE body declaring dataLen data
// bytes and carrying data.
func pictureBlock(dataLen uint32, data []byte) []byte {
	var b bytes.Buffer
	be := func(v uint32) { _ = binary.Write(&b, binary.BigEndian, v) }
	be(3) // front cover
	be(uint32(len("image/jpeg")))
	b.WriteString("image/jpeg")
	be(0)  // description length
	be(1)  // width
	be(1)  // height
	be(24) // colour depth
	be(0)  // colours used
	be(dataLen)
	b.Write(data)
	return b.Bytes()
}

func flacWithPicture(pic []byte) []byte {
	var b bytes.Buffer
	b.WriteString("fLaC")
	b.Write([]byte{0x00, 0x00, 0x00, 34}) // STREAMINFO, 34 bytes
	b.Write(make([]byte, 34))
	n := len(pic)
	b.Write([]byte{0x86, byte(n >> 16), byte(n >> 8), byte(n)}) // last block, PICTURE
	b.Write(pic)
	return b.Bytes()
}

// oggWithPicture carries pic as METADATA_BLOCK_PICTURE.
func oggWithPicture(pic []byte) []byte {
	return oggWithComments("METADATA_BLOCK_PICTURE=" + base64.StdEncoding.EncodeToString(pic))
}

// oggWithComments is a one-page Ogg stream whose only packet is a Vorbis
// comment header.
func oggWithComments(comments ...string) []byte {
	var pkt bytes.Buffer
	le := func(v uint32) { _ = binary.Write(&pkt, binary.LittleEndian, v) }
	pkt.WriteString("\x03vorbis")
	le(uint32(len("test")))
	pkt.WriteString("test")
	le(uint32(len(comments)))
	for _, comment := range comments {
		le(uint32(len(comment)))
		pkt.WriteString(comment)
	}

	var lacing []byte
	for n := pkt.Len(); ; n -= 255 {
		if n < 255 {
			lacing = append(lacing, byte(n))
			break
		}
		lacing = append(lacing, 255)
	}
	var page bytes.Buffer
	page.WriteString("OggS")
	page.WriteByte(0)    // version
	page.WriteByte(0x02) // beginning of stream
	page.Write(make([]byte, 8))
	_ = binary.Write(&page, binary.LittleEndian, uint32(1)) // serial
	_ = binary.Write(&page, binary.LittleEndian, uint32(0)) // sequence
	page.Write(make([]byte, 4))                             // CRC, filled below
	page.WriteByte(byte(len(lacing)))
	page.Write(lacing)
	page.Write(pkt.Bytes())
	out := page.Bytes()
	binary.LittleEndian.PutUint32(out[22:], oggCRC(out))
	return out
}

func oggCRC(b []byte) uint32 {
	var crc uint32
	for _, v := range b {
		crc ^= uint32(v) << 24
		for range 8 {
			if crc&0x80000000 != 0 {
				crc = crc<<1 ^ 0x04c11db7
			} else {
				crc <<= 1
			}
		}
	}
	return crc
}

func TestReadTagFromBoundsPictureLength(t *testing.T) {
	for name, file := range map[string][]byte{
		"flac": flacWithPicture(pictureBlock(0xFFFFFFFF, nil)),
		"ogg":  oggWithPicture(pictureBlock(0xFFFFFFFF, nil)),
	} {
		t.Run(name, func(t *testing.T) {
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			_, _ = readTagFrom(bytes.NewReader(file)) // an error is fine; a 4 GiB make is not
			runtime.ReadMemStats(&after)
			if grew := after.TotalAlloc - before.TotalAlloc; grew > 64<<20 {
				t.Fatalf("reading a %d-byte %s allocated %d MiB", len(file), name, grew>>20)
			}
		})
	}
}

func TestReadTagFromKeepsEmbeddedPicture(t *testing.T) {
	art := append([]byte{0xFF, 0xD8, 0xFF, 0xE0}, bytes.Repeat([]byte{0x42}, 3000)...)
	for name, file := range map[string][]byte{
		"flac": flacWithPicture(pictureBlock(uint32(len(art)), art)),
		"ogg":  oggWithPicture(pictureBlock(uint32(len(art)), art)),
	} {
		t.Run(name, func(t *testing.T) {
			m, err := readTagFrom(bytes.NewReader(file))
			if err != nil {
				t.Fatalf("read: %v", err)
			}
			p := m.Picture()
			if p == nil || !bytes.Equal(p.Data, art) || p.MIMEType != "image/jpeg" {
				t.Fatalf("picture = %+v", p)
			}
		})
	}
}
