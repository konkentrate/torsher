#include "ltbridge.h"

#include <libtorrent/add_torrent_params.hpp>
#include <libtorrent/alert_types.hpp>
#include <libtorrent/announce_entry.hpp>
#include <libtorrent/error_code.hpp>
#include <libtorrent/session.hpp>
#include <libtorrent/settings_pack.hpp>
#include <libtorrent/torrent_flags.hpp>
#include <libtorrent/torrent_handle.hpp>
#include <libtorrent/torrent_info.hpp>
#include <libtorrent/bencode.hpp>
#include <libtorrent/create_torrent.hpp>
#include <libtorrent/magnet_uri.hpp>

#include <algorithm>
#include <chrono>
#include <cstring>
#include <thread>
#include <map>
#include <mutex>
#include <set>
#include <string>
#include <vector>

namespace {

std::string json_escape(const std::string& in) {
	std::string out;
	out.reserve(in.size() + 8);
	for (char c : in) {
		switch (c) {
			case '"': out += "\\\""; break;
			case '\\': out += "\\\\"; break;
			case '\n': out += "\\n"; break;
			case '\r': out += "\\r"; break;
			case '\t': out += "\\t"; break;
			default:
				if (static_cast<unsigned char>(c) < 0x20) {
					out += ' ';
				} else {
					out += c;
				}
		}
	}
	return out;
}

// Tracker URLs carry passkeys; only the host may leave the process.
std::string host_of(const std::string& url) {
	auto scheme = url.find("://");
	auto start = scheme == std::string::npos ? 0 : scheme + 3;
	auto at = url.find('@', start);
	if (at != std::string::npos) start = at + 1;
	auto end = url.find_first_of("/?#", start);
	std::string host = url.substr(start, end == std::string::npos ? std::string::npos : end - start);
	auto colon = host.find(':');
	if (colon != std::string::npos) host.resize(colon);
	return host;
}

void set_err(char* err, int errlen, const std::string& message) {
	if (err == nullptr || errlen <= 0) return;
	size_t n = std::min(message.size(), static_cast<size_t>(errlen - 1));
	std::memcpy(err, message.data(), n);
	err[n] = 0;
}

std::string announce_event_name(lt::event_t event) {
	switch (event) {
		case lt::event_t::started: return "started";
		case lt::event_t::stopped: return "stopped";
		case lt::event_t::completed: return "completed";
		case lt::event_t::paused: return "paused";
		default: return "none";
	}
}

struct torrent_entry {
	lt::torrent_handle handle;
	std::set<int> deadlines;
	int tracker_error = 0;
	std::string tracker_host;
};

} // namespace

struct lt_session {
	lt::session ses;
	std::mutex mu;
	std::map<int, torrent_entry> torrents;
	int next_id = 1;
	bool disable_pex = false;

	lt_session(lt::settings_pack const& pack, bool no_pex)
		: ses(pack, lt::session::add_default_plugins), disable_pex(no_pex) {}
};

extern "C" {

lt_session* lt_session_new(const char* listen, const char* outgoing, int enable_dht, int enable_pex, int enable_lsd,
	int enable_upnp, int encrypt_mode, long long download_limit, long long upload_limit,
	int conns_limit, char* err, int errlen) {
	try {
		lt::settings_pack p;
		p.set_str(lt::settings_pack::listen_interfaces, listen == nullptr ? "0.0.0.0:0" : listen);
		if (outgoing != nullptr && outgoing[0] != 0) {
			p.set_str(lt::settings_pack::outgoing_interfaces, outgoing);
		}
		p.set_bool(lt::settings_pack::enable_dht, enable_dht != 0);
		p.set_bool(lt::settings_pack::enable_lsd, enable_lsd != 0);
		p.set_bool(lt::settings_pack::enable_upnp, enable_upnp != 0);
		p.set_bool(lt::settings_pack::enable_natpmp, enable_upnp != 0);
		p.set_bool(lt::settings_pack::allow_multiple_connections_per_ip, false);
		int enc = encrypt_mode == LT_ENC_REQUIRE ? lt::settings_pack::pe_forced : lt::settings_pack::pe_enabled;
		p.set_int(lt::settings_pack::in_enc_policy, enc);
		p.set_int(lt::settings_pack::out_enc_policy, enc);
		p.set_int(lt::settings_pack::allowed_enc_level, lt::settings_pack::pe_both);
		// Streaming: a deep request queue lets sequential downloads starve a
		// seek for seconds. Torsher's window re-issues deadlines each second.
		p.set_int(lt::settings_pack::max_out_request_queue, 100);
		p.set_int(lt::settings_pack::request_queue_time, 1);
		p.set_bool(lt::settings_pack::ignore_limits_on_local_network, false);
		if (download_limit > 0) p.set_int(lt::settings_pack::download_rate_limit, static_cast<int>(download_limit));
		if (upload_limit > 0) p.set_int(lt::settings_pack::upload_rate_limit, static_cast<int>(upload_limit));
		if (conns_limit > 0) p.set_int(lt::settings_pack::connections_limit, conns_limit);
		p.set_int(lt::settings_pack::alert_mask,
			lt::alert_category::error | lt::alert_category::status | lt::alert_category::tracker |
				lt::alert_category::storage | lt::alert_category::connect);
		auto* s = new lt_session(p, enable_pex == 0);
		return s;
	} catch (std::exception const& e) {
		set_err(err, errlen, e.what());
		return nullptr;
	}
}

void lt_session_delete(lt_session* s) {
	if (s == nullptr) return;
	delete s;
}

int lt_add_torrent(lt_session* s, const char* metainfo, int len, const char* save_path,
	const int* selected, int nsel, const int* high, int nhigh, const int* low, int nlow,
	int paused, int private_torrent, char* err, int errlen) {
	if (s == nullptr || metainfo == nullptr || len <= 0 || save_path == nullptr) {
		set_err(err, errlen, "invalid arguments");
		return 0;
	}
	try {
		lt::error_code ec;
		auto ti = std::make_shared<lt::torrent_info>(metainfo, len);
		if (ti->num_files() < 0) {
			set_err(err, errlen, "invalid metainfo");
			return 0;
		}
		lt::add_torrent_params atp;
		atp.ti = ti;
		atp.save_path = save_path;
		atp.flags &= ~lt::torrent_flags::auto_managed;
		atp.flags &= ~lt::torrent_flags::paused;
		if (paused) atp.flags |= lt::torrent_flags::paused;
		if (s->disable_pex) atp.flags |= lt::torrent_flags::disable_pex;
		atp.flags &= ~lt::torrent_flags::duplicate_is_error;

		// Trackers come from the metainfo explicitly: setting atp.ti alone does
		// not copy announce URLs. A private torrent keeps only its primary
		// tracker, matching Torsher's policy.
		auto trackers = ti->trackers();
		if (ti->priv()) {
			if (!trackers.empty()) {
				atp.trackers.push_back(trackers.front().url);
				atp.tracker_tiers.push_back(0);
			}
		} else {
			for (auto const& t : trackers) {
				atp.trackers.push_back(t.url);
				atp.tracker_tiers.push_back(t.tier);
			}
		}

		auto handle = s->ses.add_torrent(atp, ec);
		if (ec) {
			set_err(err, errlen, ec.message());
			return 0;
		}

		int files = ti->num_files();
		std::vector<int> priority(static_cast<size_t>(files), 0);
		for (int i = 0; i < nsel; ++i) {
			int index = selected[i];
			if (index >= 0 && index < files) priority[static_cast<size_t>(index)] = 4;
		}
		for (int i = 0; i < nhigh; ++i) {
			int index = high[i];
			if (index >= 0 && index < files && priority[static_cast<size_t>(index)] != 0)
				priority[static_cast<size_t>(index)] = 7;
		}
		for (int i = 0; i < nlow; ++i) {
			int index = low[i];
			if (index >= 0 && index < files && priority[static_cast<size_t>(index)] != 0)
				priority[static_cast<size_t>(index)] = 1;
		}
		for (int i = 0; i < files; ++i) {
			auto index = lt::file_index_t(i);
			if (ti->file_at(index).pad_file) {
				priority[static_cast<size_t>(i)] = 0;
			}
		}
		std::vector<lt::download_priority_t> lp(priority.size());
		for (size_t i = 0; i < priority.size(); ++i) lp[i] = lt::download_priority_t(static_cast<unsigned char>(priority[i]));
		if (!lp.empty()) handle.prioritize_files(lp);
		if (private_torrent) {
			// libtorrent merges trackers from the torrent_info; a private
			// torrent must announce through exactly one endpoint.
			std::vector<lt::announce_entry> primary;
			if (!atp.trackers.empty()) {
				lt::announce_entry entry(atp.trackers.front());
				entry.tier = 0;
				primary.push_back(entry);
			}
			handle.replace_trackers(primary);
		}

		std::lock_guard<std::mutex> lock(s->mu);
		int id = s->next_id++;
		s->torrents[id] = torrent_entry{handle, {}, 0, {}};
		return id;
	} catch (std::exception const& e) {
		set_err(err, errlen, e.what());
		return 0;
	}
}

int lt_add_magnet(lt_session* s, const char* magnet, const char* save_path, int paused,
	char* err, int errlen) {
	if (s == nullptr || magnet == nullptr || save_path == nullptr) {
		set_err(err, errlen, "invalid arguments");
		return 0;
	}
	try {
		lt::error_code ec;
		lt::add_torrent_params atp;
		lt::parse_magnet_uri(magnet, atp, ec);
		if (ec) {
			set_err(err, errlen, ec.message());
			return 0;
		}
		atp.save_path = save_path;
		atp.flags &= ~lt::torrent_flags::auto_managed;
		atp.flags &= ~lt::torrent_flags::paused;
		if (paused) atp.flags |= lt::torrent_flags::paused;
		if (s->disable_pex) atp.flags |= lt::torrent_flags::disable_pex;
		auto handle = s->ses.add_torrent(atp, ec);
		if (ec) {
			set_err(err, errlen, ec.message());
			return 0;
		}
		std::lock_guard<std::mutex> lock(s->mu);
		int id = s->next_id++;
		s->torrents[id] = torrent_entry{handle, {}, 0, {}};
		return id;
	} catch (std::exception const& e) {
		set_err(err, errlen, e.what());
		return 0;
	}
}

int lt_torrent_metainfo(lt_session* s, int id, char* out, int outlen) {
	if (s == nullptr || out == nullptr || outlen <= 0) return 0;
	std::lock_guard<std::mutex> lock(s->mu);
	auto it = s->torrents.find(id);
	if (it == s->torrents.end()) return 0;
	auto ti = it->second.handle.torrent_file();
	if (!ti) return 0;
	try {
		lt::create_torrent ct(*ti);
		for (auto const& tracker : ti->trackers()) ct.add_tracker(tracker.url, tracker.tier);
		auto entry = ct.generate();
		std::vector<char> buf;
		lt::bencode(std::back_inserter(buf), entry);
		size_t n = std::min(buf.size(), static_cast<size_t>(outlen));
		std::memcpy(out, buf.data(), n);
		return static_cast<int>(n);
	} catch (std::exception const&) {
		return 0;
	}
}

int lt_remove_torrent(lt_session* s, int id) {
	if (s == nullptr) return 0;
	std::lock_guard<std::mutex> lock(s->mu);
	auto it = s->torrents.find(id);
	if (it == s->torrents.end()) return 0;
	try {
		s->ses.remove_torrent(it->second.handle);
	} catch (std::exception const&) {
		return 0;
	}
	s->torrents.erase(it);
	return 1;
}

int lt_remove_torrent_sync(lt_session* s, int id, int timeout_ms) {
	if (s == nullptr) return 0;
	lt::torrent_handle handle;
	{
		std::lock_guard<std::mutex> lock(s->mu);
		auto it = s->torrents.find(id);
		if (it == s->torrents.end()) return 0;
		handle = it->second.handle;
		s->torrents.erase(it);
	}
	try {
		s->ses.remove_torrent(handle);
	} catch (std::exception const&) {
		return 0;
	}
	auto deadline = std::chrono::steady_clock::now() + std::chrono::milliseconds(timeout_ms);
	while (handle.is_valid() && std::chrono::steady_clock::now() < deadline) {
		std::this_thread::sleep_for(std::chrono::milliseconds(20));
	}
	return handle.is_valid() ? 0 : 1;
}

int lt_pause_torrent(lt_session* s, int id, int paused) {
	if (s == nullptr) return 0;
	std::lock_guard<std::mutex> lock(s->mu);
	auto it = s->torrents.find(id);
	if (it == s->torrents.end()) return 0;
	if (paused) {
		it->second.handle.pause();
	} else {
		it->second.handle.resume();
	}
	return 1;
}

int lt_set_file_priority(lt_session* s, int id, int index, int priority) {
	if (s == nullptr) return 0;
	std::lock_guard<std::mutex> lock(s->mu);
	auto it = s->torrents.find(id);
	if (it == s->torrents.end()) return 0;
	auto ti = it->second.handle.torrent_file();
	if (!ti || index < 0 || index >= ti->num_files()) return 0;
	it->second.handle.file_priority(lt::file_index_t(index), lt::download_priority_t(static_cast<unsigned char>(priority)));
	return 1;
}

int lt_set_files(lt_session* s, int id, const int* selected, int nsel,
	const int* high, int nhigh, const int* low, int nlow) {
	if (s == nullptr) return 0;
	std::lock_guard<std::mutex> lock(s->mu);
	auto it = s->torrents.find(id);
	if (it == s->torrents.end()) return 0;
	auto ti = it->second.handle.torrent_file();
	if (!ti) return 0;
	int files = ti->num_files();
	std::vector<lt::download_priority_t> lp(static_cast<size_t>(files), lt::download_priority_t(0));
	for (int i = 0; i < nsel; ++i) {
		if (selected[i] >= 0 && selected[i] < files) lp[static_cast<size_t>(selected[i])] = lt::download_priority_t(4);
	}
	for (int i = 0; i < nhigh; ++i) {
		if (high[i] >= 0 && high[i] < files) lp[static_cast<size_t>(high[i])] = lt::download_priority_t(7);
	}
	for (int i = 0; i < nlow; ++i) {
		if (low[i] >= 0 && low[i] < files && lp[static_cast<size_t>(low[i])] != lt::download_priority_t(0))
			lp[static_cast<size_t>(low[i])] = lt::download_priority_t(1);
	}
	it->second.handle.prioritize_files(lp);
	return 1;
}

int lt_torrent_status(lt_session* s, int id, lt_status* out) {
	if (s == nullptr || out == nullptr) return 0;
	std::lock_guard<std::mutex> lock(s->mu);
	auto it = s->torrents.find(id);
	if (it == s->torrents.end()) return 0;
	auto const& entry = it->second;
	try {
		auto st = entry.handle.status(lt::torrent_handle::query_accurate_download_counters |
			lt::torrent_handle::query_pieces);
		std::memset(out, 0, sizeof(*out));
		switch (st.state) {
			case lt::torrent_status::queued_for_checking: out->state = 0; break;
			case lt::torrent_status::checking_files: out->state = 1; break;
			case lt::torrent_status::downloading_metadata: out->state = 2; break;
			case lt::torrent_status::downloading: out->state = 2; break;
			case lt::torrent_status::finished: out->state = 3; break;
			case lt::torrent_status::seeding: out->state = 4; break;
			case lt::torrent_status::allocating: out->state = 5; break;
			case lt::torrent_status::checking_resume_data: out->state = 1; break;
			default: out->state = 0; break;
		}
		out->has_metadata = st.has_metadata ? 1 : 0;
		{
			auto ti = entry.handle.torrent_file();
			out->is_private = ti && ti->priv() ? 1 : 0;
		}
		out->is_paused = (st.flags & lt::torrent_flags::paused) != lt::torrent_flags_t{} ? 1 : 0;
		out->is_finished = st.is_finished ? 1 : 0;
		out->is_seeding = st.is_seeding ? 1 : 0;
		out->num_pieces = st.num_pieces;
		out->num_peers = st.num_peers;
		out->num_seeds = st.num_seeds;
		out->num_complete = st.num_complete >= 0 ? st.num_complete : -1;
		out->num_incomplete = st.num_incomplete >= 0 ? st.num_incomplete : -1;
		out->download_rate = st.download_rate;
		out->upload_rate = st.upload_rate;
		out->error_code = st.errc ? st.errc.value() : 0;
		out->tracker_error = entry.tracker_error;
		out->total_done = st.total_done;
		out->total_wanted = st.total_wanted;
		out->total_uploaded = st.total_upload;
		out->total_downloaded = st.total_download;
		out->total_failed = st.total_failed_bytes;
		int have = 0;
		if (st.pieces.size() > 0) {
			for (int i = 0; i < st.num_pieces; ++i) {
				if (st.pieces[lt::piece_index_t(i)] == true) ++have;
			}
		}
		out->have_pieces = have;
		return 1;
	} catch (std::exception const&) {
		return 0;
	}
}

int lt_is_piece_complete(lt_session* s, int id, int piece) {
	if (s == nullptr) return 0;
	std::lock_guard<std::mutex> lock(s->mu);
	auto it = s->torrents.find(id);
	if (it == s->torrents.end()) return 0;
	auto ti = it->second.handle.torrent_file();
	if (!ti || piece < 0 || piece >= ti->num_pieces()) return 0;
	return it->second.handle.have_piece(lt::piece_index_t(piece)) ? 1 : 0;
}

int lt_torrent_pieces(lt_session* s, int id, char* out, int outlen) {
	if (s == nullptr || out == nullptr || outlen <= 0) return 0;
	std::lock_guard<std::mutex> lock(s->mu);
	auto it = s->torrents.find(id);
	if (it == s->torrents.end()) return 0;
	auto st = it->second.handle.status(lt::torrent_handle::query_pieces);
	int n = std::min(st.num_pieces, outlen);
	for (int i = 0; i < n; ++i) {
		out[i] = st.pieces[lt::piece_index_t(i)] ? 1 : 0;
	}
	return st.num_pieces;
}

int lt_piece_priority(lt_session* s, int id, int piece) {
	if (s == nullptr) return -1;
	std::lock_guard<std::mutex> lock(s->mu);
	auto it = s->torrents.find(id);
	if (it == s->torrents.end()) return -1;
	return static_cast<int>(static_cast<unsigned char>(it->second.handle.piece_priority(lt::piece_index_t(piece))));
}

int lt_keep_primary_tracker(lt_session* s, int id) {
	if (s == nullptr) return 0;
	std::lock_guard<std::mutex> lock(s->mu);
	auto it = s->torrents.find(id);
	if (it == s->torrents.end()) return 0;
	auto const trackers = it->second.handle.trackers();
	if (trackers.size() <= 1) return 1;
	std::vector<lt::announce_entry> primary;
	lt::announce_entry entry(trackers.front().url);
	entry.tier = 0;
	primary.push_back(entry);
	it->second.handle.replace_trackers(primary);
	return 1;
}

int lt_force_recheck(lt_session* s, int id) {
	if (s == nullptr) return 0;
	std::lock_guard<std::mutex> lock(s->mu);
	auto it = s->torrents.find(id);
	if (it == s->torrents.end()) return 0;
	it->second.handle.force_recheck();
	return 1;
}

int lt_ensure_pieces(lt_session* s, int id, const int* pieces, int n, int deadline_ms) {
	if (s == nullptr) return 0;
	std::lock_guard<std::mutex> lock(s->mu);
	auto it = s->torrents.find(id);
	if (it == s->torrents.end()) return 0;
	auto& entry = it->second;
	std::set<int> wanted;
	for (int i = 0; i < n; ++i) {
		if (pieces[i] < 0) continue;
		wanted.insert(pieces[i]);
	}
	for (int piece : entry.deadlines) {
		if (wanted.count(piece) == 0) {
			entry.handle.reset_piece_deadline(lt::piece_index_t(piece));
			entry.handle.piece_priority(lt::piece_index_t(piece), lt::download_priority_t(4));
		}
	}
	int step = 0;
	for (int piece : wanted) {
		entry.handle.piece_priority(lt::piece_index_t(piece), lt::download_priority_t(7));
		entry.handle.set_piece_deadline(lt::piece_index_t(piece), deadline_ms + step * 20,
			lt::torrent_handle::alert_when_available);
		++step;
	}
	entry.deadlines = std::move(wanted);
	return 1;
}

int lt_exclusive_pieces(lt_session* s, int id, const int* pieces, int n, int deadline_ms) {
	if (s == nullptr) return 0;
	std::lock_guard<std::mutex> lock(s->mu);
	auto it = s->torrents.find(id);
	if (it == s->torrents.end()) return 0;
	auto& entry = it->second;
	auto ti = entry.handle.torrent_file();
	if (!ti) return 0;
	int count = ti->num_pieces();
	std::set<int> wanted;
	for (int i = 0; i < n; ++i) wanted.insert(pieces[i]);
	for (int i = 0; i < count; ++i) {
		auto p = lt::piece_index_t(i);
		entry.handle.piece_priority(p, wanted.count(i) ? lt::download_priority_t(7) : lt::download_priority_t(0));
		if (wanted.count(i)) entry.handle.set_piece_deadline(p, deadline_ms + i, lt::torrent_handle::alert_when_available);
	}
	return 1;
}

int lt_clear_deadlines(lt_session* s, int id) {
	if (s == nullptr) return 0;
	std::lock_guard<std::mutex> lock(s->mu);
	auto it = s->torrents.find(id);
	if (it == s->torrents.end()) return 0;
	for (int piece : it->second.deadlines) it->second.handle.reset_piece_deadline(lt::piece_index_t(piece));
	it->second.deadlines.clear();
	return 1;
}

int lt_session_listen_port(lt_session* s) {
	if (s == nullptr) return 0;
	return static_cast<int>(s->ses.listen_port());
}

int lt_add_peer(lt_session* s, int id, const char* ip, int port) {
	if (s == nullptr || ip == nullptr || port <= 0) return 0;
	std::lock_guard<std::mutex> lock(s->mu);
	auto it = s->torrents.find(id);
	if (it == s->torrents.end()) return 0;
	lt::error_code ec;
	auto address = lt::make_address(ip, ec);
	if (ec) return 0;
	it->second.handle.connect_peer(lt::tcp::endpoint(address, static_cast<unsigned short>(port)), {});
	return 1;
}

int lt_session_apply_limits(lt_session* s, long long download_limit, long long upload_limit, int conns_limit) {
	if (s == nullptr) return 0;
	lt::settings_pack p;
	p.set_int(lt::settings_pack::download_rate_limit, static_cast<int>(download_limit));
	p.set_int(lt::settings_pack::upload_rate_limit, static_cast<int>(upload_limit));
	if (conns_limit > 0) p.set_int(lt::settings_pack::connections_limit, conns_limit);
	s->ses.apply_settings(p);
	return 1;
}

static std::string id_of_handle(lt_session* s, lt::torrent_handle const& handle) {
	std::lock_guard<std::mutex> lock(s->mu);
	for (auto& [id, entry] : s->torrents) {
		if (entry.handle == handle) return std::to_string(id);
	}
	return "0";
}

int lt_drain_alerts(lt_session* s, char* out, int outlen) {
	if (s == nullptr || out == nullptr || outlen <= 1) return -1;
	std::vector<lt::alert*> alerts;
	s->ses.pop_alerts(&alerts);
	std::string json = "[";
	bool first = true;
	for (auto* a : alerts) {
		std::string type;
		switch (a->type()) {
			case lt::add_torrent_alert::alert_type: type = "add_torrent"; break;
			case lt::metadata_received_alert::alert_type: type = "metadata_received"; break;
			case lt::tracker_error_alert::alert_type: type = "tracker_error"; break;
			case lt::tracker_reply_alert::alert_type: type = "tracker_reply"; break;
			case lt::tracker_announce_alert::alert_type: type = "tracker_announce"; break;
			case lt::torrent_finished_alert::alert_type: type = "torrent_finished"; break;
			case lt::file_error_alert::alert_type: type = "file_error"; break;
			case lt::listen_succeeded_alert::alert_type: type = "listen_succeeded"; break;
			default: continue;
		}
		if (!first) json += ',';
		first = false;
		json += "{\"type\":\"" + type + "\"";
		if (auto* ta = lt::alert_cast<lt::add_torrent_alert>(a)) {
			if (!ta->error) {
				std::lock_guard<std::mutex> lock(s->mu);
				for (auto& [id, entry] : s->torrents) {
					if (entry.handle == ta->handle) {
						json += ",\"id\":" + std::to_string(id);
						break;
					}
				}
			}
			if (ta->error) json += ",\"error\":\"" + json_escape(ta->error.message()) + "\"";
		} else if (auto* te = lt::alert_cast<lt::tracker_error_alert>(a)) {
			json += ",\"host\":\"" + json_escape(host_of(te->url)) + "\"";
			json += ",\"error\":\"" + json_escape(te->error.message()) + "\"";
			json += ",\"times\":" + std::to_string(te->times_in_row);
			int next = 0;
			{
				std::lock_guard<std::mutex> lock(s->mu);
				for (auto& [id, entry] : s->torrents) {
					if (entry.handle == te->handle) {
						entry.tracker_error = 1;
						entry.tracker_host = host_of(te->url);
						next = id;
						break;
					}
				}
			}
			if (next != 0) json += ",\"id\":" + std::to_string(next);
		} else if (auto* tr = lt::alert_cast<lt::tracker_reply_alert>(a)) {
			json += ",\"host\":\"" + json_escape(host_of(tr->url)) + "\"";
			json += ",\"numPeers\":" + std::to_string(tr->num_peers);
			json += ",\"id\":" + id_of_handle(s, tr->handle);
		} else if (auto* tn = lt::alert_cast<lt::tracker_announce_alert>(a)) {
			json += ",\"host\":\"" + json_escape(host_of(tn->url)) + "\"";
			json += ",\"event\":\"" + announce_event_name(tn->event) + "\"";
			json += ",\"id\":" + id_of_handle(s, tn->handle);
		} else if (auto* fe = lt::alert_cast<lt::file_error_alert>(a)) {
			json += ",\"error\":\"" + json_escape(fe->error.message()) + "\"";
		} else if (auto* ls = lt::alert_cast<lt::listen_succeeded_alert>(a)) {
			json += ",\"endpoint\":\"" + json_escape(ls->endpoint.address().to_string()) + ":" +
				std::to_string(ls->endpoint.port()) + "\"";
		}
		json += '}';
	}
	json += ']';
	size_t n = std::min(json.size(), static_cast<size_t>(outlen - 1));
	std::memcpy(out, json.data(), n);
	out[n] = 0;
	return static_cast<int>(n);
}

} // extern "C"
