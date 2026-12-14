package registry_test

import (
	"archive/tar"
	"bytes"
	"compress/flate"
	"compress/gzip"
	"context"
	"encoding/binary"
	"encoding/json"
	"hash/crc32"
	"testing"
	"time"

	"github.com/containerd/containerd/images"
	"github.com/lf-edge/edge-containers/pkg/registry"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

const rootPath = "rootfs.img"

// tarOf returns a tar holding the named files in order.
func tarOf(t *testing.T, files ...struct {
	name string
	data []byte
}) []byte {
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	for _, f := range files {
		if err := tw.WriteHeader(&tar.Header{Name: f.name, Mode: 0o644, Size: int64(len(f.data))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(f.data); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// gzipGo compresses with compress/gzip.
func gzipGo(t *testing.T, raw []byte) []byte {
	var b bytes.Buffer
	zw := gzip.NewWriter(&b)
	if _, err := zw.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// gzipSyncFlushThenEmptyFinal ends the deflate stream the way skopeo's layer
// compression does: a sync flush (00 00 ff ff) followed by an empty
// fixed-Huffman final block (03 00). A gzip reader then returns the last data
// and io.EOF in separate reads.
func gzipSyncFlushThenEmptyFinal(t *testing.T, raw []byte) []byte {
	var b bytes.Buffer
	b.Write([]byte{0x1f, 0x8b, 8, 0, 0, 0, 0, 0, 0, 0xff})
	fw, err := flate.NewWriter(&b, flate.BestSpeed)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fw.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := fw.Flush(); err != nil {
		t.Fatal(err)
	}
	b.Write([]byte{0x03, 0x00})
	var trailer [8]byte
	binary.LittleEndian.PutUint32(trailer[0:], crc32.ChecksumIEEE(raw))
	binary.LittleEndian.PutUint32(trailer[4:], uint32(len(raw)))
	b.Write(trailer[:])
	return b.Bytes()
}

func TestFilesTargetPushTarLayer(t *testing.T) {
	root := bytes.Repeat([]byte("eve-rootfs"), 20000)
	other := []byte("not wanted")
	tarRoot := tarOf(t, struct {
		name string
		data []byte
	}{rootPath, root})
	tarOtherFirst := tarOf(t,
		struct {
			name string
			data []byte
		}{"other", other},
		struct {
			name string
			data []byte
		}{rootPath, root})

	tests := []struct {
		name      string
		mediaType string
		blob      []byte
	}{
		{"gzip sync flush then empty final block", ocispec.MediaTypeImageLayerGzip, gzipSyncFlushThenEmptyFinal(t, tarRoot)},
		{"docker media type, same stream end", images.MediaTypeDockerSchema2LayerGzip, gzipSyncFlushThenEmptyFinal(t, tarRoot)},
		{"compress/gzip", ocispec.MediaTypeImageLayerGzip, gzipGo(t, tarRoot)},
		{"uncompressed tar", ocispec.MediaTypeImageLayer, tarRoot},
		{"entry without a writer first", ocispec.MediaTypeImageLayerGzip, gzipSyncFlushThenEmptyFinal(t, tarOtherFirst)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			ft := &registry.FilesTarget{Root: &out, AcceptHash: true}
			ctx := context.Background()
			pusher, err := ft.Pusher(ctx, "")
			if err != nil {
				t.Fatal(err)
			}

			config, err := json.Marshal(ocispec.Image{Config: ocispec.ImageConfig{Labels: map[string]string{registry.AnnotationRootPath: "/" + rootPath}}})
			if err != nil {
				t.Fatal(err)
			}
			cdesc := ocispec.Descriptor{MediaType: registry.MimeTypeECIConfig, Digest: digest.FromBytes(config), Size: int64(len(config))}
			cw, err := pusher.Push(ctx, cdesc)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := cw.Write(config); err != nil {
				t.Fatal(err)
			}
			if err := cw.Commit(ctx, cdesc.Size, cdesc.Digest); err != nil {
				t.Fatal(err)
			}

			desc := ocispec.Descriptor{MediaType: tt.mediaType, Digest: digest.FromBytes(tt.blob), Size: int64(len(tt.blob))}
			w, err := pusher.Push(ctx, desc)
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				for off := 0; off < len(tt.blob); off += 32768 {
					end := min(off+32768, len(tt.blob))
					if _, err := w.Write(tt.blob[off:end]); err != nil {
						done <- err
						return
					}
				}
				done <- w.Commit(ctx, desc.Size, desc.Digest)
			}()
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("layer push did not finish: writer blocked")
			}
			if !bytes.Equal(out.Bytes(), root) {
				t.Fatalf("root disk: got %d bytes, want %d", out.Len(), len(root))
			}
		})
	}
}

func TestFilesTargetPushCorruptLayer(t *testing.T) {
	var out bytes.Buffer
	ft := &registry.FilesTarget{Root: &out, AcceptHash: true}
	ctx := context.Background()
	pusher, err := ft.Pusher(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	blob := bytes.Repeat([]byte("not gzip"), 50000)
	desc := ocispec.Descriptor{MediaType: ocispec.MediaTypeImageLayerGzip, Digest: digest.FromBytes(blob), Size: int64(len(blob))}
	w, err := pusher.Push(ctx, desc)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		if _, err := w.Write(blob); err != nil {
			done <- err
			return
		}
		done <- w.Commit(ctx, desc.Size, desc.Digest)
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("corrupt layer pushed without error")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("corrupt layer push did not finish: writer blocked")
	}
}
