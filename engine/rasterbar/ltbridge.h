#ifndef TORSHER_LTBRIDGE_H
#define TORSHER_LTBRIDGE_H

#include <stddef.h>

#ifdef __cplusplus
extern "C" {
#endif

typedef struct lt_session lt_session;

enum {
	LT_ENC_PREFER = 0,
	LT_ENC_REQUIRE = 1,
};

typedef struct lt_status {
	int state; /* 0 queued, 1 checking, 2 downloading, 3 finished, 4 seeding, 5 allocating */
	int has_metadata;
	int is_private;
	int is_paused;
	int is_finished;
	int is_seeding;
	int num_pieces;
	int have_pieces;
	int num_peers;
	int num_seeds;
	int num_complete;
	int num_incomplete;
	int download_rate;
	int upload_rate;
	int error_code;
	int tracker_error; /* last tracker alert category, 0 none */
	long long total_done;
	long long total_wanted;
	long long total_uploaded;
	long long total_downloaded;
	long long total_failed;
} lt_status;

/* Returns NULL on failure and writes a message into err/errlen. */
lt_session* lt_session_new(const char* listen, const char* outgoing, int enable_dht, int enable_pex, int enable_lsd,
	int enable_upnp, int encrypt_mode, long long download_limit, long long upload_limit,
	int conns_limit, char* err, int errlen);

void lt_session_delete(lt_session* s);

/* Adds a torrent from metainfo bytes. selected/high/low are file indexes.
   Returns a positive handle id or 0 on failure. */
int lt_add_torrent(lt_session* s, const char* metainfo, int len, const char* save_path,
	const int* selected, int nsel, const int* high, int nhigh, const int* low, int nlow,
	int paused, int private_torrent, char* err, int errlen);

int lt_add_magnet(lt_session* s, const char* magnet, const char* save_path, int paused,
	char* err, int errlen);
/* Writes the bencoded .torrent of a torrent with metadata; returns bytes or 0. */
int lt_torrent_metainfo(lt_session* s, int id, char* out, int outlen);
int lt_remove_torrent(lt_session* s, int id);
/* Removes a torrent and waits until libtorrent has released its storage. */
int lt_remove_torrent_sync(lt_session* s, int id, int timeout_ms);
int lt_pause_torrent(lt_session* s, int id, int paused);
int lt_set_file_priority(lt_session* s, int id, int index, int priority);
int lt_set_files(lt_session* s, int id, const int* selected, int nsel,
	const int* high, int nhigh, const int* low, int nlow);
int lt_torrent_status(lt_session* s, int id, lt_status* out);
int lt_is_piece_complete(lt_session* s, int id, int piece);
/* Writes one 0/1 byte per piece; returns the piece count. */
int lt_torrent_pieces(lt_session* s, int id, char* out, int outlen);
int lt_piece_priority(lt_session* s, int id, int piece);
int lt_force_recheck(lt_session* s, int id);
/* Keeps only the first announce URL (private torrents announce once). */
int lt_keep_primary_tracker(lt_session* s, int id);

/* Sets high-priority deadlines for the given pieces and clears deadlines on
   every other piece. deadline_ms is the delay for the first piece; following
   pieces are spaced 20ms apart. */
int lt_ensure_pieces(lt_session* s, int id, const int* pieces, int n, int deadline_ms);
int lt_clear_deadlines(lt_session* s, int id);
int lt_exclusive_pieces(lt_session* s, int id, const int* pieces, int n, int deadline_ms);

int lt_session_apply_limits(lt_session* s, long long download_limit, long long upload_limit, int conns_limit);
/* Port the session actually listens on (0 before it is known). */
int lt_session_listen_port(lt_session* s);
int lt_add_peer(lt_session* s, int id, const char* ip, int port);

/* Drains pending alerts into a JSON array. Returns the number of bytes written
   (truncated to outlen) or -1 on error. */
int lt_drain_alerts(lt_session* s, char* out, int outlen);

#ifdef __cplusplus
}
#endif

#endif
