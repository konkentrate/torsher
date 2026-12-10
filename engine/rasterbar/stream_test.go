//go:build rasterbar

package rasterbar

import (
	"testing"

	"github.com/anacrolix/torrent/metainfo"
)

func testStreamReader(file torrentFile, pieceLength int64) *streamReader {
	return &streamReader{
		file: file,
		t:    &torrent{info: &metainfo.Info{PieceLength: pieceLength}},
	}
}

// A file that is not the first one in the torrent starts at a non-zero offset:
// its read position must be translated into torrent-wide piece indices, or the
// reader waits on — and gives deadlines to — the pieces of the files before it.
func TestStreamPiecesIncludeFileOffset(t *testing.T) {
	const pieceLength = 256 << 10
	// E01 is 600 KiB, so E02 starts inside E01's third piece.
	episodeOne := torrentFile{Index: 0, Length: 600 << 10}
	episodeTwo := torrentFile{Index: 1, Length: 1 << 20, Offset: 600 << 10}

	tests := []struct {
		name        string
		file        torrentFile
		pos, want   int64
		first, last int
	}{
		{"start of the first file", episodeOne, 0, pieceLength, 0, 0},
		{"start of the second file", episodeTwo, 0, pieceLength, 2, 3},
		{"second file inside the shared piece", episodeTwo, 100, pieceLength, 2, 3},
		{"window across pieces", episodeTwo, pieceLength, pieceLength, 3, 4},
		{"window at the end of the file", episodeTwo, 1 << 20, pieceLength, 0, -1},
		{"past the end of the file", episodeTwo, 2 << 20, pieceLength, 0, -1},
		{"empty window", episodeTwo, 0, 0, 0, -1},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			r := testStreamReader(test.file, pieceLength)
			first, last := r.pieces(test.pos, test.want)

			if first != test.first || last != test.last {
				t.Fatalf("pieces(%d, %d) = %d..%d, want %d..%d",
					test.pos, test.want, first, last, test.first, test.last)
			}
		})
	}
}

// The wanted window keeps the same offset: readahead of the second file must
// not descend into the pieces of the first one.
func TestStreamWantedPiecesStartAtFileOffset(t *testing.T) {
	const pieceLength = 256 << 10
	// Fourth file of a torrent, starting at 3 MiB, 8 MiB long.
	r := testStreamReader(torrentFile{
		Index:  3,
		Length: 8 << 20,
		Offset: 3 << 20,
	}, pieceLength)

	pieces := r.wantedPieces()
	if len(pieces) != (8<<20)/pieceLength {
		t.Fatalf("wanted %d pieces, want %d", len(pieces), (8<<20)/pieceLength)
	}
	if pieces[0] != 12 || pieces[len(pieces)-1] != 43 {
		t.Fatalf("wanted pieces %d..%d, want 12..43",
			pieces[0], pieces[len(pieces)-1])
	}
}
