// Package gst is a deliberately tiny cgo shim over the stable GStreamer 1.0 C API:
// launch a pipeline, find an element by name, pull from appsink, push to appsrc,
// read errors off the bus. It replaces generated bindings, which track a single
// GStreamer release; this compiles against 1.20 through 1.28 and with MinGW.
package gst

/*
#cgo pkg-config: gstreamer-1.0 gstreamer-app-1.0 gstreamer-video-1.0
#include <stdlib.h>
#include <string.h>
#include <gst/gst.h>
#include <gst/app/gstappsink.h>
#include <gst/app/gstappsrc.h>
#include <gst/video/video.h>

static GstElement *blite_launch(const char *desc, char **err) {
	GError *e = NULL;
	GstElement *p = gst_parse_launch(desc, &e);
	if (e != NULL) {
		*err = g_strdup(e->message);
		g_error_free(e);
		if (p != NULL) gst_object_unref(p);
		return NULL;
	}
	return p;
}

static GstElement *blite_by_name(GstElement *bin, const char *name) {
	return gst_bin_get_by_name(GST_BIN(bin), name);
}

static int blite_set_state(GstElement *e, int state) {
	return gst_element_set_state(e, (GstState)state) != GST_STATE_CHANGE_FAILURE;
}

// Pulls one sample; copies its data into *out (g_malloc'd). Returns 1 on data,
// 0 on timeout, -1 on EOS/flushing.
static int blite_pull(GstElement *sink, guint64 timeout_ns, void **out, gsize *len, guint64 *dur) {
	GstSample *s = gst_app_sink_try_pull_sample(GST_APP_SINK(sink), timeout_ns);
	if (s == NULL) {
		return gst_app_sink_is_eos(GST_APP_SINK(sink)) ? -1 : 0;
	}
	GstBuffer *b = gst_sample_get_buffer(s);
	GstMapInfo m;
	if (b == NULL || !gst_buffer_map(b, &m, GST_MAP_READ)) {
		gst_sample_unref(s);
		return 0;
	}
	*out = g_memdup2(m.data, m.size);
	*len = m.size;
	*dur = GST_BUFFER_DURATION_IS_VALID(b) ? GST_BUFFER_DURATION(b) : 0;
	gst_buffer_unmap(b, &m);
	gst_sample_unref(s);
	return 1;
}

// Pulls one sample without copying it: *out is a reference (unref it).
// Returns like blite_pull.
static int blite_pull_sample(GstElement *sink, guint64 timeout_ns, GstSample **out) {
	GstSample *s = gst_app_sink_try_pull_sample(GST_APP_SINK(sink), timeout_ns);
	if (s == NULL) {
		return gst_app_sink_is_eos(GST_APP_SINK(sink)) ? -1 : 0;
	}
	*out = s;
	return 1;
}

static void blite_sample_unref(GstSample *s) { gst_sample_unref(s); }

// Copies the luma plane of a planar YUV or GRAY8 sample into *out (g_free
// it). Returns 0 for other formats or if it can't be mapped.
static int blite_sample_luma(GstSample *s, guint8 **out, int *w, int *h, int *stride) {
	GstCaps *caps = gst_sample_get_caps(s);
	GstBuffer *buf = gst_sample_get_buffer(s);
	GstVideoInfo info;
	if (caps == NULL || buf == NULL || !gst_video_info_from_caps(&info, caps)) {
		return 0;
	}
	switch (GST_VIDEO_INFO_FORMAT(&info)) {
	case GST_VIDEO_FORMAT_GRAY8: case GST_VIDEO_FORMAT_I420: case GST_VIDEO_FORMAT_NV12:
		break;
	default:
		return 0;
	}
	GstVideoFrame f;
	if (!gst_video_frame_map(&f, &info, buf, GST_MAP_READ)) {
		return 0;
	}
	*w = GST_VIDEO_FRAME_COMP_WIDTH(&f, 0);
	*h = GST_VIDEO_FRAME_COMP_HEIGHT(&f, 0);
	*stride = GST_VIDEO_FRAME_COMP_STRIDE(&f, 0);
	gsize n = (gsize)(*stride) * (gsize)(*h);
	*out = g_malloc(n);
	memcpy(*out, GST_VIDEO_FRAME_COMP_DATA(&f, 0), n);
	gst_video_frame_unmap(&f);
	return 1;
}

// Pushes the frame of s to an appsrc (again), sharing its memory: without
// timestamps, so a do-timestamp appsrc stamps it with the time now, lasting
// dur, in s's caps at fps frames a second.
static int blite_push_frame(GstElement *src, GstSample *s, guint64 dur, gint fps) {
	GstBuffer *b = gst_sample_get_buffer(s);
	GstCaps *caps = gst_sample_get_caps(s);
	if (b == NULL || caps == NULL) return 0;
	GstCaps *want = gst_caps_copy(caps);
	gst_caps_set_simple(want, "framerate", GST_TYPE_FRACTION, fps, 1, NULL);
	GstCaps *have = gst_app_src_get_caps(GST_APP_SRC(src));
	if (have == NULL || !gst_caps_is_equal(have, want)) gst_app_src_set_caps(GST_APP_SRC(src), want);
	if (have != NULL) gst_caps_unref(have);
	gst_caps_unref(want);
	b = gst_buffer_copy(b);
	GST_BUFFER_PTS(b) = GST_CLOCK_TIME_NONE;
	GST_BUFFER_DTS(b) = GST_CLOCK_TIME_NONE;
	GST_BUFFER_DURATION(b) = dur;
	GST_BUFFER_FLAG_UNSET(b, GST_BUFFER_FLAG_DISCONT);
	return gst_app_src_push_buffer(GST_APP_SRC(src), b) == GST_FLOW_OK; // takes ownership
}

// The pushes drop the frame when its buffer can't be allocated.
static int blite_push(GstElement *src, const void *data, gsize len) {
	GstBuffer *b = gst_buffer_new_allocate(NULL, len, NULL);
	if (b == NULL) return 0;
	gst_buffer_fill(b, 0, data, len);
	return gst_app_src_push_buffer(GST_APP_SRC(src), b) == GST_FLOW_OK; // takes ownership
}

static int blite_push_dur(GstElement *src, const void *data, gsize len, guint64 dur_ns) {
	GstBuffer *b = gst_buffer_new_allocate(NULL, len, NULL);
	if (b == NULL) return 0;
	gst_buffer_fill(b, 0, data, len);
	if (dur_ns > 0) GST_BUFFER_DURATION(b) = (GstClockTime)dur_ns;
	return gst_app_src_push_buffer(GST_APP_SRC(src), b) == GST_FLOW_OK; // takes ownership
}

static guint64 blite_queued_bytes(GstElement *src) { return gst_app_src_get_current_level_bytes(GST_APP_SRC(src)); }

// Pops the next error/EOS message. Returns 0 none, 1 error, 2 EOS. On an
// error *src, *msg, *dbg and *domain are set (g_free them) and *code.
static int blite_bus_pop(GstElement *pipe, guint64 timeout_ns, char **src, char **msg, char **dbg, char **domain, int *code) {
	GstBus *bus = gst_element_get_bus(pipe);
	GstMessage *m = gst_bus_timed_pop_filtered(bus, timeout_ns, GST_MESSAGE_ERROR | GST_MESSAGE_EOS);
	gst_object_unref(bus);
	if (m == NULL) return 0;
	int r = 2;
	if (GST_MESSAGE_TYPE(m) == GST_MESSAGE_ERROR) {
		GError *e = NULL;
		gchar *d = NULL;
		gst_message_parse_error(m, &e, &d);
		*src = g_strdup(GST_MESSAGE_SRC(m) ? GST_OBJECT_NAME(GST_MESSAGE_SRC(m)) : "?");
		*msg = g_strdup(e ? e->message : "?");
		*dbg = d ? d : g_strdup("");
		*domain = g_strdup(e ? g_quark_to_string(e->domain) : "");
		*code = e ? e->code : 0;
		if (e) g_error_free(e);
		r = 1;
	}
	gst_message_unref(m);
	return r;
}

static int blite_has_factory(const char *name) {
	GstElementFactory *f = gst_element_factory_find(name);
	if (f == NULL) return 0;
	gst_object_unref(f);
	return 1;
}

static int blite_has_property(const char *factory, const char *prop) {
	GstElement *e = gst_element_factory_make(factory, NULL);
	if (e == NULL) return 0;
	int ok = g_object_class_find_property(G_OBJECT_GET_CLASS(e), prop) != NULL;
	gst_object_unref(e);
	return ok;
}

// Asks the encoder upstream of a sink for a keyframe as soon as possible.
static int blite_force_keyframe(GstElement *sink) {
	GstEvent *ev = gst_video_event_new_upstream_force_key_unit(GST_CLOCK_TIME_NONE, TRUE, 0);
	return gst_element_send_event(sink, ev);
}

static void blite_set_double(GstElement *e, const char *name, double v) { g_object_set(e, name, v, NULL); }

static void blite_set_uint(GstElement *e, const char *name, unsigned int v) { g_object_set(e, name, v, NULL); }
static void blite_set_int(GstElement *e, const char *name, int v) { g_object_set(e, name, v, NULL); }

static void blite_set_string(GstElement *e, const char *name, const char *v) { g_object_set(e, name, v, NULL); }
static char *blite_get_string(GstElement *e, const char *name) { char *v = NULL; g_object_get(e, name, &v, NULL); return v; }

static void blite_set_bool(GstElement *e, const char *name, int v) { g_object_set(e, name, (gboolean)v, NULL); }

// Sets a GstCaps property (e.g. capsfilter's "caps") from its string form.
static int blite_set_caps(GstElement *e, const char *name, const char *v) {
	GstCaps *c = gst_caps_from_string(v);
	if (c == NULL) return 0;
	g_object_set(e, name, c, NULL);
	gst_caps_unref(c);
	return 1;
}

// The caps on e's pad now (g_free them; NULL if none).
static char *blite_pad_caps(GstElement *e, const char *pad) {
	GstPad *p = gst_element_get_static_pad(e, pad);
	if (p == NULL) return NULL;
	GstCaps *c = gst_pad_get_current_caps(p);
	gst_object_unref(p);
	if (c == NULL) return NULL;
	char *s = gst_caps_to_string(c);
	gst_caps_unref(c);
	return s;
}

static int blite_has_string_property(GstElement *e, const char *name) {
	GParamSpec *p = g_object_class_find_property(G_OBJECT_GET_CLASS(e), name);
	return p != NULL && p->value_type == G_TYPE_STRING && (p->flags & G_PARAM_WRITABLE) != 0;
}

// Makes a video sink draw into an existing native window.
static int blite_set_window(GstElement *e, guintptr h) {
	if (!GST_IS_VIDEO_OVERLAY(e)) return 0;
	gst_video_overlay_set_window_handle(GST_VIDEO_OVERLAY(e), h);
	return 1;
}

static GstPadProbeReturn blite_count_probe(GstPad *pad, GstPadProbeInfo *info, gpointer n) {
	g_atomic_int_inc((gint *)n);
	return GST_PAD_PROBE_OK;
}

// Counts buffers leaving e's src pad into *n (owned by the caller).
static int blite_count_buffers(GstElement *e, gint *n) {
	GstPad *pad = gst_element_get_static_pad(e, "src");
	if (pad == NULL) return 0;
	gst_pad_add_probe(pad, GST_PAD_PROBE_TYPE_BUFFER, blite_count_probe, n, NULL);
	gst_object_unref(pad);
	return 1;
}

static gint blite_counter_get(gint *n) { return g_atomic_int_get(n); }

// Thins the buffers entering e to keep of every base (evenly spread) and
// counts the ones it lets through. A buffer a keep interval or more after
// the one before always goes through: a change on a still screen comes
// alone, and the thinning would otherwise drop it as readily as any.
typedef struct { gint keep, base, acc, passed, seen; GstClockTime last; } blite_thin;

static GstPadProbeReturn blite_thin_probe(GstPad *pad, GstPadProbeInfo *info, gpointer d) {
	blite_thin *t = d;
	gint keep = g_atomic_int_get(&t->keep);
	GstClockTime pts = GST_BUFFER_PTS(GST_PAD_PROBE_INFO_BUFFER(info));
	gboolean apart = t->seen && GST_CLOCK_TIME_IS_VALID(pts) && pts >= t->last + GST_SECOND / keep;
	if (GST_CLOCK_TIME_IS_VALID(pts)) {
		t->last = pts;
		t->seen = 1;
	}
	if (apart) {
		t->acc = 0;
	} else if (keep < t->base) {
		t->acc += keep;
		if (t->acc < t->base) return GST_PAD_PROBE_DROP;
		t->acc -= t->base;
	}
	g_atomic_int_inc(&t->passed);
	return GST_PAD_PROBE_OK;
}

static int blite_thin_add(GstElement *e, blite_thin *t) {
	GstPad *pad = gst_element_get_static_pad(e, "sink");
	if (pad == NULL) return 0;
	gst_pad_add_probe(pad, GST_PAD_PROBE_TYPE_BUFFER, blite_thin_probe, t, NULL);
	gst_object_unref(pad);
	return 1;
}

static void blite_thin_set(blite_thin *t, gint keep) { g_atomic_int_set(&t->keep, keep); }
static gint blite_thin_passed(blite_thin *t) { return g_atomic_int_get(&t->passed); }

// The peak and sum of squares of the S16 samples entering an element since
// the last take (opusenc's input: S16LE, interleaved).
typedef struct {
	GMutex m;
	gint peak;
	double sum;
	guint64 n;
} blite_meter;

static GstPadProbeReturn blite_meter_probe(GstPad *pad, GstPadProbeInfo *info, gpointer d) {
	blite_meter *mt = d;
	GstBuffer *b = GST_PAD_PROBE_INFO_BUFFER(info);
	GstMapInfo mi;
	if (b == NULL || !gst_buffer_map(b, &mi, GST_MAP_READ)) return GST_PAD_PROBE_OK;
	const gint16 *s = (const gint16 *)mi.data;
	gsize n = mi.size / 2;
	gint peak = 0;
	double sum = 0;
	for (gsize i = 0; i < n; i++) {
		gint v = s[i] < 0 ? -(gint)s[i] : s[i];
		if (v > peak) peak = v;
		sum += (double)v * v;
	}
	gst_buffer_unmap(b, &mi);
	g_mutex_lock(&mt->m);
	if (peak > mt->peak) mt->peak = peak;
	mt->sum += sum;
	mt->n += n;
	g_mutex_unlock(&mt->m);
	return GST_PAD_PROBE_OK;
}

static int blite_meter_add(GstElement *e, blite_meter *mt) {
	GstPad *pad = gst_element_get_static_pad(e, "sink");
	if (pad == NULL) return 0;
	g_mutex_init(&mt->m);
	gst_pad_add_probe(pad, GST_PAD_PROBE_TYPE_BUFFER, blite_meter_probe, mt, NULL);
	gst_object_unref(pad);
	return 1;
}

static void blite_meter_take(blite_meter *mt, gint *peak, double *sum, guint64 *n) {
	g_mutex_lock(&mt->m);
	*peak = mt->peak; *sum = mt->sum; *n = mt->n;
	mt->peak = 0; mt->sum = 0; mt->n = 0;
	g_mutex_unlock(&mt->m);
}

static void blite_meter_free(blite_meter *mt) {
	g_mutex_clear(&mt->m);
	free(mt);
}

// The gaps between consecutive buffers leaving an element, by arrival
// (monotonic clock, us) and by timestamp (ns, -1 without one), up to cap.
typedef struct {
	GMutex m;
	gint64 last_wall;
	GstClockTime last_pts;
	guint n, cap;
	gint64 *wall, *pts;
} blite_gaps;

static GstPadProbeReturn blite_gaps_probe(GstPad *pad, GstPadProbeInfo *info, gpointer d) {
	blite_gaps *g = d;
	GstBuffer *b = GST_PAD_PROBE_INFO_BUFFER(info);
	gint64 now = g_get_monotonic_time();
	GstClockTime pts = b ? GST_BUFFER_PTS(b) : GST_CLOCK_TIME_NONE;
	g_mutex_lock(&g->m);
	if (g->last_wall > 0 && g->n < g->cap) {
		g->wall[g->n] = now - g->last_wall;
		g->pts[g->n] = GST_CLOCK_TIME_IS_VALID(pts) && GST_CLOCK_TIME_IS_VALID(g->last_pts) ? (gint64)(pts - g->last_pts) : -1;
		g->n++;
	}
	g->last_wall = now;
	g->last_pts = pts;
	g_mutex_unlock(&g->m);
	return GST_PAD_PROBE_OK;
}

static blite_gaps *blite_gaps_add(GstElement *e, guint cap) {
	GstPad *pad = gst_element_get_static_pad(e, "src");
	if (pad == NULL) return NULL;
	blite_gaps *g = calloc(1, sizeof(blite_gaps));
	g_mutex_init(&g->m);
	g->last_pts = GST_CLOCK_TIME_NONE;
	g->cap = cap;
	g->wall = calloc(cap, sizeof(gint64));
	g->pts = calloc(cap, sizeof(gint64));
	gst_pad_add_probe(pad, GST_PAD_PROBE_TYPE_BUFFER, blite_gaps_probe, g, NULL);
	gst_object_unref(pad);
	return g;
}

// Copies the gaps so far into wall and pts (cap entries each) and starts over.
static guint blite_gaps_take(blite_gaps *g, gint64 *wall, gint64 *pts) {
	g_mutex_lock(&g->m);
	guint n = g->n;
	memcpy(wall, g->wall, n * sizeof(gint64));
	memcpy(pts, g->pts, n * sizeof(gint64));
	g->n = 0;
	g_mutex_unlock(&g->m);
	return n;
}

static void blite_gaps_free(blite_gaps *g) {
	g_mutex_clear(&g->m);
	free(g->wall);
	free(g->pts);
	free(g);
}

// Pointer events a video sink sends upstream (GstNavigation), collected
// for polling from Go: the last pointer position, a move counter, and
// the left clicks since the last poll.
typedef struct {
	GMutex m;
	double x, y;
	guint moves;
	int clicks;
	double cx[16], cy[16];
	int down, pressed; // left button held; pressed since the last poll at px, py
	double px, py;
} blite_nav;

static GstPadProbeReturn blite_nav_probe(GstPad *pad, GstPadProbeInfo *info, gpointer d) {
	GstEvent *ev = GST_PAD_PROBE_INFO_EVENT(info);
	if (ev == NULL || GST_EVENT_TYPE(ev) != GST_EVENT_NAVIGATION) return GST_PAD_PROBE_OK;
	blite_nav *n = d;
	double x, y;
	if (!gst_navigation_event_get_coordinates(ev, &x, &y)) return GST_PAD_PROBE_OK;
	GstNavigationEventType t = gst_navigation_event_get_type(ev);
	gint button = 0;
	g_mutex_lock(&n->m);
	if (t == GST_NAVIGATION_EVENT_MOUSE_MOVE) {
		n->x = x; n->y = y; n->moves++;
	} else if (t == GST_NAVIGATION_EVENT_MOUSE_BUTTON_PRESS &&
	           gst_navigation_event_parse_mouse_button_event(ev, &button, NULL, NULL) && button == 1) {
		n->x = x; n->y = y; n->moves++;
		n->down = 1; n->pressed = 1; n->px = x; n->py = y;
	} else if (t == GST_NAVIGATION_EVENT_MOUSE_BUTTON_RELEASE &&
	           gst_navigation_event_parse_mouse_button_event(ev, &button, NULL, NULL) && button == 1) {
		n->x = x; n->y = y; n->moves++;
		n->down = 0;
		if (n->clicks < 16) { n->cx[n->clicks] = x; n->cy[n->clicks] = y; n->clicks++; }
	}
	g_mutex_unlock(&n->m);
	return GST_PAD_PROBE_OK;
}

static void blite_nav_free(gpointer d) {
	blite_nav *n = d;
	g_mutex_clear(&n->m);
	g_free(n);
}

// Watches navigation events reaching e's src pad. The state is freed with
// the pad, so poll it only while the pipeline lives.
static blite_nav *blite_nav_watch(GstElement *e) {
	GstPad *pad = gst_element_get_static_pad(e, "src");
	if (pad == NULL) return NULL;
	blite_nav *n = g_new0(blite_nav, 1);
	g_mutex_init(&n->m);
	gst_pad_add_probe(pad, GST_PAD_PROBE_TYPE_EVENT_UPSTREAM, blite_nav_probe, n, blite_nav_free);
	gst_object_unref(pad);
	return n;
}

// Copies the state out and clears the clicks. Returns the click count.
static int blite_nav_poll(blite_nav *n, double *x, double *y, guint *moves, double *cx, double *cy,
                          int *down, int *pressed, double *px, double *py) {
	g_mutex_lock(&n->m);
	*x = n->x; *y = n->y; *moves = n->moves;
	*down = n->down; *pressed = n->pressed; *px = n->px; *py = n->py;
	n->pressed = 0;
	int c = n->clicks;
	for (int i = 0; i < c; i++) { cx[i] = n->cx[i]; cy[i] = n->cy[i]; }
	n->clicks = 0;
	g_mutex_unlock(&n->m);
	return c;
}

// Sets a property of one of e's pads (e.g. a compositor input's alpha).
static int blite_pad_set_double(GstElement *e, const char *pad, const char *name, double v) {
	GstPad *p = gst_element_get_static_pad(e, pad);
	if (p == NULL) return 0;
	g_object_set(p, name, v, NULL);
	gst_object_unref(p);
	return 1;
}

// Sends a pointer event upstream from a sink, as a window would (tests):
// kind 0 a move, 1 a left-button release (a click), 2 a press.
static int blite_send_mouse(GstElement *sink, int kind, double x, double y) {
	GstEvent *ev = kind == 1 ? gst_navigation_event_new_mouse_button_release(1, x, y, GST_NAVIGATION_MODIFIER_NONE)
	             : kind == 2 ? gst_navigation_event_new_mouse_button_press(1, x, y, GST_NAVIGATION_MODIFIER_NONE)
	                         : gst_navigation_event_new_mouse_move(x, y, GST_NAVIGATION_MODIFIER_NONE);
	GstPad *pad = gst_element_get_static_pad(sink, "sink");
	if (pad == NULL) { gst_event_unref(ev); return 0; }
	gboolean ok = gst_pad_push_event(pad, ev);
	gst_object_unref(pad);
	return ok;
}

// Hands a pointer button event on a sink's window to the sink, which maps it
// from window to video pixels and sends it upstream like the events it gets
// itself. For the clicks a sink doesn't ask X for (see SendButton).
static int blite_nav_button(GstElement *e, int press, int button, double x, double y) {
	if (!GST_IS_NAVIGATION(e)) return 0;
	const char *ev = button == 0 ? "mouse-move" : press ? "mouse-button-press" : "mouse-button-release";
	gst_navigation_send_mouse_event(GST_NAVIGATION(e), ev, button, x, y);
	return 1;
}

static void blite_unref(GstElement *e) { gst_object_unref(e); }

// The file of the plugin that provides factory (g_free it), or NULL.
static char *blite_factory_file(const char *name) {
	GstElementFactory *f = gst_element_factory_find(name);
	if (f == NULL) return NULL;
	GstPlugin *p = gst_plugin_feature_get_plugin(GST_PLUGIN_FEATURE(f));
	gst_object_unref(f);
	if (p == NULL) return NULL;
	char *s = g_strdup(gst_plugin_get_filename(p));
	gst_object_unref(p);
	return s;
}
static void blite_init(void) { gst_init(NULL, NULL); }

// blite_demote_decoders sets the rank of every decoder that can take caps,
// except the names in allow, to NONE, so decodebin never picks them. It
// returns the demoted names, comma-separated (g_free), or NULL.
static gchar *blite_demote_decoders(const char *caps, const char **allow, int n) {
	GstCaps *want = gst_caps_from_string(caps);
	if (want == NULL) return NULL;
	GString *out = g_string_new(NULL);
	GList *list = gst_registry_get_feature_list(gst_registry_get(), GST_TYPE_ELEMENT_FACTORY);
	for (GList *l = list; l != NULL; l = l->next) {
		GstElementFactory *f = GST_ELEMENT_FACTORY(l->data);
		const gchar *klass = gst_element_factory_get_metadata(f, GST_ELEMENT_METADATA_KLASS);
		if (klass == NULL || strstr(klass, "Decoder") == NULL) continue;
		if (!gst_element_factory_can_sink_any_caps(f, want)) continue;
		const gchar *name = gst_plugin_feature_get_name(GST_PLUGIN_FEATURE(f));
		gboolean ok = FALSE;
		for (int i = 0; i < n && !ok; i++) ok = g_strcmp0(name, allow[i]) == 0;
		if (ok || gst_plugin_feature_get_rank(GST_PLUGIN_FEATURE(f)) == GST_RANK_NONE) continue;
		gst_plugin_feature_set_rank(GST_PLUGIN_FEATURE(f), GST_RANK_NONE);
		if (out->len > 0) g_string_append_c(out, ',');
		g_string_append(out, name);
	}
	gst_plugin_feature_list_free(list);
	gst_caps_unref(want);
	return g_string_free(out, out->len == 0);
}
*/
import "C"

import (
	"errors"
	"math"
	"strings"
	"sync"
	"time"
	"unsafe"
)

var initOnce sync.Once

// Init initialises GStreamer once.
func Init() { initOnce.Do(func() { C.blite_init(); startTrimmer(); setX11ErrorHandler() }) }

// HasFactory reports whether an element factory (plugin) is installed.
func HasFactory(name string) bool {
	Init()
	cs := C.CString(name)
	defer C.free(unsafe.Pointer(cs))
	return C.blite_has_factory(cs) == 1
}

// HasProperty reports whether elements from factory have property prop.
func HasProperty(factory, prop string) bool {
	Init()
	cf, cp := C.CString(factory), C.CString(prop)
	defer C.free(unsafe.Pointer(cf))
	defer C.free(unsafe.Pointer(cp))
	return C.blite_has_property(cf, cp) == 1
}

// Element is a reference to a GstElement.
type Element struct{ p *C.GstElement }

// Pipeline is a launched pipeline. Teardown is two steps so callers can stop
// their pull loops in between: SetNull (unblocks Pull), then Free.
type Pipeline struct {
	Element
}

// Launch parses a gst-launch description.
func Launch(desc string) (*Pipeline, error) {
	Init()
	cs := C.CString(desc)
	defer C.free(unsafe.Pointer(cs))
	var cerr *C.char
	p := C.blite_launch(cs, &cerr)
	if p == nil {
		msg := "parse failed"
		if cerr != nil {
			msg = C.GoString(cerr)
			C.g_free(C.gpointer(cerr))
		}
		return nil, errors.New(msg)
	}
	return &Pipeline{Element: Element{p}}, nil
}

// ByName finds a named element in the pipeline. The caller owns the reference
// and must Release it before Free.
func (p *Pipeline) ByName(name string) (*Element, error) {
	cs := C.CString(name)
	defer C.free(unsafe.Pointer(cs))
	e := C.blite_by_name(p.p, cs)
	if e == nil {
		return nil, errors.New("no element named " + name)
	}
	return &Element{e}, nil
}

// Release drops an element reference from ByName.
func (e *Element) Release() {
	if e != nil && e.p != nil {
		C.blite_unref(e.p)
		e.p = nil
	}
}

const (
	stateNull    = 1
	statePaused  = 3
	statePlaying = 4
)

// Play starts the pipeline.
func (p *Pipeline) Play() error {
	if C.blite_set_state(p.p, statePlaying) == 0 {
		return errors.New("pipeline failed to start")
	}
	return nil
}

// Pause pauses the pipeline. Live sources (ximagesrc, d3d11screencapturesrc)
// stop producing until Play, and the running time doesn't advance meanwhile,
// so timestamps continue without a gap.
func (p *Pipeline) Pause() error {
	if C.blite_set_state(p.p, statePaused) == 0 {
		return errors.New("pipeline failed to pause")
	}
	return nil
}

// SetNull stops the pipeline; blocked Pull calls return.
func (p *Pipeline) SetNull() { C.blite_set_state(p.p, stateNull) }

// Free drops the pipeline reference. Call after SetNull and after every
// element from ByName has been Released.
func (p *Pipeline) Free() { p.Release() }

// ErrTimeout is returned by Pull when no sample arrived in time.
var ErrTimeout = errors.New("timeout")

// ErrEOS is returned by Pull once the appsink is at end of stream or flushing.
var ErrEOS = errors.New("end of stream")

// Pull takes one sample from an appsink, copying its data.
func (e *Element) Pull(timeout time.Duration) ([]byte, time.Duration, error) {
	var (
		data unsafe.Pointer
		n    C.gsize
		dur  C.guint64
	)
	switch C.blite_pull(e.p, C.guint64(timeout), &data, &n, &dur) {
	case 1:
		b := C.GoBytes(data, C.int(n))
		C.g_free(C.gpointer(data))
		return b, time.Duration(dur), nil
	case 0:
		return nil, 0, ErrTimeout
	}
	return nil, 0, ErrEOS
}

// Sample is a frame pulled from an appsink without copying it.
type Sample struct{ s *C.GstSample }

// PullSample takes one sample from an appsink, sharing its memory. Free it.
func (e *Element) PullSample(timeout time.Duration) (*Sample, error) {
	var s *C.GstSample
	switch C.blite_pull_sample(e.p, C.guint64(timeout), &s) {
	case 1:
		return &Sample{s}, nil
	case 0:
		return nil, ErrTimeout
	}
	return nil, ErrEOS
}

// Luma copies s's luma plane (GRAY8, I420 or NV12 only): w x h pixels,
// stride bytes per row.
func (s *Sample) Luma() (y []byte, w, h, stride int, ok bool) {
	var (
		data         *C.guint8
		cw, ch, cstr C.int
	)
	if C.blite_sample_luma(s.s, &data, &cw, &ch, &cstr) != 1 {
		return nil, 0, 0, 0, false
	}
	y = C.GoBytes(unsafe.Pointer(data), cstr*ch)
	C.g_free(C.gpointer(data))
	return y, int(cw), int(ch), int(cstr), true
}

// Free releases s (nil is fine).
func (s *Sample) Free() {
	if s != nil {
		C.blite_sample_unref(s.s)
	}
}

// PushFrame hands the frame of s to a do-timestamp appsrc, which stamps it
// with the time now: the same frame can go out more than once. It lasts d,
// and its caps say fps.
func (e *Element) PushFrame(s *Sample, d time.Duration, fps int) bool {
	return C.blite_push_frame(e.p, s.s, C.guint64(max(d, 0)), C.gint(fps)) == 1
}

// Push hands a buffer to an appsrc; false if it was dropped (no memory for
// it, or the appsrc is flushing).
func (e *Element) Push(b []byte) bool {
	if len(b) == 0 {
		return true
	}
	return C.blite_push(e.p, unsafe.Pointer(&b[0]), C.gsize(len(b))) == 1
}

// QueuedBytes is how much an appsrc holds that downstream hasn't taken yet.
func (e *Element) QueuedBytes() uint64 { return uint64(C.blite_queued_bytes(e.p)) }

// PushDur hands a buffer with an explicit duration to an appsrc.
func (e *Element) PushDur(b []byte, d time.Duration) bool {
	if len(b) == 0 {
		return true
	}
	return C.blite_push_dur(e.p, unsafe.Pointer(&b[0]), C.gsize(len(b)), C.guint64(max(d, 0))) == 1
}

// ForceKeyframe sends an upstream force-key-unit event from this (sink) element.
func (e *Element) ForceKeyframe() bool { return C.blite_force_keyframe(e.p) == 1 }

// SetDouble sets a gdouble property (e.g. volume's "volume").
func (e *Element) SetDouble(name string, v float64) {
	cs := C.CString(name)
	defer C.free(unsafe.Pointer(cs))
	C.blite_set_double(e.p, cs, C.double(v))
}

// SetUint sets a guint property (e.g. an encoder's "bitrate").
func (e *Element) SetUint(name string, v uint) {
	cs := C.CString(name)
	defer C.free(unsafe.Pointer(cs))
	C.blite_set_uint(e.p, cs, C.uint(v))
}

// SetInt sets a gint property (e.g. videorate's "max-rate").
func (e *Element) SetInt(name string, v int) {
	cs := C.CString(name)
	defer C.free(unsafe.Pointer(cs))
	C.blite_set_int(e.p, cs, C.int(v))
}

// SetBool sets a boolean property (e.g. valve's "drop").
func (e *Element) SetBool(name string, v bool) {
	cs := C.CString(name)
	defer C.free(unsafe.Pointer(cs))
	b := C.int(0)
	if v {
		b = 1
	}
	C.blite_set_bool(e.p, cs, b)
}

// SetWindow makes a video sink draw into the native window h (an X11
// window id or a Win32 HWND). It reports false if e isn't a video sink.
func (e *Element) SetWindow(h uintptr) bool { return C.blite_set_window(e.p, C.guintptr(h)) == 1 }

// SetString sets a string property (e.g. textoverlay's "text").
func (e *Element) SetString(name, v string) {
	cs, cv := C.CString(name), C.CString(v)
	defer C.free(unsafe.Pointer(cs))
	defer C.free(unsafe.Pointer(cv))
	C.blite_set_string(e.p, cs, cv)
}

// SetCaps sets a caps property (e.g. capsfilter's "caps") from its string
// form. It reports false if v doesn't parse.
func (e *Element) SetCaps(name, v string) bool {
	cs, cv := C.CString(name), C.CString(v)
	defer C.free(unsafe.Pointer(cs))
	defer C.free(unsafe.Pointer(cv))
	return C.blite_set_caps(e.p, cs, cv) == 1
}

// PadCaps is the caps on e's pad now, e.g. "src" ("" if not negotiated).
func (e *Element) PadCaps(pad string) string {
	cp := C.CString(pad)
	defer C.free(unsafe.Pointer(cp))
	v := C.blite_pad_caps(e.p, cp)
	if v == nil {
		return ""
	}
	defer C.g_free(C.gpointer(v))
	return C.GoString(v)
}

// HasStringProperty reports whether e has a writable string property
// called name (SetString on anything else only logs a GLib critical).
func (e *Element) HasStringProperty(name string) bool {
	cs := C.CString(name)
	defer C.free(unsafe.Pointer(cs))
	return C.blite_has_string_property(e.p, cs) == 1
}

// GetString reads a string property ("" if unset).
func (e *Element) GetString(name string) string {
	cs := C.CString(name)
	defer C.free(unsafe.Pointer(cs))
	v := C.blite_get_string(e.p, cs)
	if v == nil {
		return ""
	}
	defer C.g_free(C.gpointer(v))
	return C.GoString(v)
}

// SrcCaps is what e's src pad negotiated ("" before it has).
func (e *Element) SrcCaps() string { return e.PadCaps("src") }

// Version is the GStreamer library's version, e.g. "GStreamer 1.28.8".
func Version() string {
	Init()
	return takeString(C.gst_version_string())
}

// DemoteDecoders keeps decodebin from picking any decoder for caps that
// isn't in allow, by ranking the others NONE. It returns the ones it demoted.
func DemoteDecoders(caps string, allow []string) []string {
	Init()
	cc := C.CString(caps)
	defer C.free(unsafe.Pointer(cc))
	names := make([]*C.char, len(allow)+1)
	for i, a := range allow {
		names[i] = C.CString(a)
		defer C.free(unsafe.Pointer(names[i]))
	}
	out := takeString(C.blite_demote_decoders(cc, &names[0], C.int(len(allow))))
	if out == "" {
		return nil
	}
	return strings.Split(out, ",")
}

// FactoryFile is the plugin file that provides factory ("" if none).
func FactoryFile(factory string) string {
	Init()
	cs := C.CString(factory)
	defer C.free(unsafe.Pointer(cs))
	return takeString(C.blite_factory_file(cs))
}

// takeString converts and frees a g_malloc'd string.
func takeString(s *C.char) string {
	if s == nil {
		return ""
	}
	defer C.g_free(C.gpointer(s))
	return C.GoString(s)
}

// BusError is an error message from a pipeline's bus, with its GError
// domain and code so callers can tell a busy or missing device apart.
type BusError struct {
	Src    string // the element that posted it
	Domain string // GError domain, e.g. "gst-resource-error-quark"
	Code   int    // GError code within Domain, e.g. GST_RESOURCE_ERROR_BUSY
	Msg    string
	Debug  string
}

// GStreamer error domains (g_quark_to_string of the GError domain).
const (
	DomainCore     = "gst-core-error-quark"
	DomainLibrary  = "gst-library-error-quark"
	DomainResource = "gst-resource-error-quark"
	DomainStream   = "gst-stream-error-quark"
)

// GstResourceError codes (DomainResource).
const (
	ResourceFailed        = 1
	ResourceNotFound      = 3
	ResourceBusy          = 4
	ResourceOpenRead      = 5
	ResourceOpenWrite     = 6
	ResourceOpenReadWrite = 7
	ResourceRead          = 9
	ResourceSettings      = 13
	ResourceNotAuthorized = 15
)

func (e *BusError) Error() string { return e.Src + ": " + e.Msg + " (" + e.Debug + ")" }

// BusError waits up to timeout for an error or EOS. It returns nil if
// neither came, ErrEOS, or a *BusError.
func (p *Pipeline) BusError(timeout time.Duration) error {
	var src, msg, dbg, dom *C.char
	var code C.int
	switch C.blite_bus_pop(p.p, C.guint64(timeout), &src, &msg, &dbg, &dom, &code) {
	case 1:
		e := &BusError{Src: C.GoString(src), Domain: C.GoString(dom), Code: int(code), Msg: C.GoString(msg), Debug: C.GoString(dbg)}
		for _, c := range []*C.char{src, msg, dbg, dom} {
			C.g_free(C.gpointer(c))
		}
		return e
	case 2:
		return ErrEOS
	}
	return nil
}

// Counter counts the buffers leaving an element's src pad.
type Counter struct{ n *C.gint }

// CountBuffers starts counting e's output buffers. Free the counter only
// once the pipeline is in NULL (no more buffers).
func (e *Element) CountBuffers() (*Counter, bool) {
	n := (*C.gint)(C.calloc(1, C.size_t(unsafe.Sizeof(C.gint(0)))))
	if C.blite_count_buffers(e.p, n) != 1 {
		C.free(unsafe.Pointer(n))
		return nil, false
	}
	return &Counter{n: n}, true
}

// Load returns the count so far.
func (c *Counter) Load() int { return int(C.blite_counter_get(c.n)) }

// Free releases the counter.
func (c *Counter) Free() { C.free(unsafe.Pointer(c.n)) }

// Thinner lets through only some of the buffers entering an element:
// fps of every base, spread evenly, and any that comes 1/fps s or more
// after the one before. The frames keep their timestamps, so
// the caps (and the encoder's idea of the frame rate) stay as they are.
type Thinner struct {
	t    *C.blite_thin
	base int
}

// Thin starts thinning e's input at base frames per second (nothing is
// dropped until SetFPS). Free it only once the pipeline is in NULL.
func (e *Element) Thin(base int) (*Thinner, bool) {
	t := (*C.blite_thin)(C.calloc(1, C.size_t(unsafe.Sizeof(C.blite_thin{}))))
	t.keep, t.base = C.gint(base), C.gint(base)
	if C.blite_thin_add(e.p, t) != 1 {
		C.free(unsafe.Pointer(t))
		return nil, false
	}
	return &Thinner{t: t, base: base}, true
}

// SetFPS keeps fps frames per second (base or more: all of them).
func (t *Thinner) SetFPS(fps int) { C.blite_thin_set(t.t, C.gint(min(max(fps, 1), t.base))) }

// Passed is how many buffers it let through.
func (t *Thinner) Passed() int { return int(C.blite_thin_passed(t.t)) }

// Free releases it.
func (t *Thinner) Free() { C.free(unsafe.Pointer(t.t)) }

// Meter measures the 16-bit audio entering an element.
type Meter struct{ m *C.blite_meter }

// Meter starts measuring e's input (S16 samples). Free it only once the
// pipeline is in NULL.
func (e *Element) Meter() (*Meter, bool) {
	m := (*C.blite_meter)(C.calloc(1, C.size_t(unsafe.Sizeof(C.blite_meter{}))))
	if C.blite_meter_add(e.p, m) != 1 {
		C.free(unsafe.Pointer(m))
		return nil, false
	}
	return &Meter{m: m}, true
}

// Take returns the peak and RMS level (dBFS, floored at -96) since the
// previous Take; ok is false when no samples came.
func (m *Meter) Take() (peakDB, rmsDB float64, ok bool) {
	var peak C.gint
	var sum C.double
	var n C.guint64
	C.blite_meter_take(m.m, &peak, &sum, &n)
	if n == 0 {
		return 0, 0, false
	}
	return dBFS(float64(peak) / 32768), dBFS(math.Sqrt(float64(sum)/float64(n)) / 32768), true
}

func dBFS(v float64) float64 {
	if v <= 0 {
		return -96
	}
	return max(-96, 20*math.Log10(v))
}

// Free releases it.
func (m *Meter) Free() { C.blite_meter_free(m.m) }

// Gaps records the time between consecutive buffers leaving an element,
// to catch stalls an average frame rate hides.
type Gaps struct {
	g   *C.blite_gaps
	cap int
}

// WatchGaps starts recording e's output gaps, up to max of them between
// Takes. Free it only once the pipeline is in NULL.
func (e *Element) WatchGaps(max int) (*Gaps, bool) {
	g := C.blite_gaps_add(e.p, C.guint(max))
	if g == nil {
		return nil, false
	}
	return &Gaps{g: g, cap: max}, true
}

// Take returns the gaps since the last Take: by arrival, and by buffer
// timestamp (-1 where a buffer had none).
func (g *Gaps) Take() (arrival, pts []time.Duration) {
	wall := make([]C.gint64, g.cap)
	ts := make([]C.gint64, g.cap)
	n := int(C.blite_gaps_take(g.g, &wall[0], &ts[0]))
	arrival, pts = make([]time.Duration, n), make([]time.Duration, n)
	for i := 0; i < n; i++ {
		arrival[i] = time.Duration(wall[i]) * time.Microsecond
		pts[i] = time.Duration(ts[i])
		if ts[i] < 0 {
			pts[i] = -1
		}
	}
	return arrival, pts
}

// Free releases it.
func (g *Gaps) Free() { C.blite_gaps_free(g.g) }

// Nav is the pointer state of a video window (see WatchNav).
type Nav struct{ n *C.blite_nav }

// Pointer is a position in the video's pixels.
type Pointer struct{ X, Y float64 }

// WatchNav collects the pointer events a video sink sends upstream through
// e (an element whose src pad leads to the sink). It is valid while the
// pipeline lives; nil if e has no src pad.
func (e *Element) WatchNav() *Nav {
	n := C.blite_nav_watch(e.p)
	if n == nil {
		return nil
	}
	return &Nav{n}
}

// NavState is what Poll saw.
type NavState struct {
	At     Pointer   // the last pointer position
	Moves  uint      // grows with every move
	Clicks []Pointer // left-button releases since the previous Poll
	Down   bool      // the left button is held
	Press  *Pointer  // where it went down, if since the previous Poll
}

// Poll returns the pointer state and the clicks since the previous Poll.
func (n *Nav) Poll() NavState {
	var x, y, px, py C.double
	var mv C.guint
	var down, pressed C.int
	var cx, cy [16]C.double
	c := int(C.blite_nav_poll(n.n, &x, &y, &mv, &cx[0], &cy[0], &down, &pressed, &px, &py))
	st := NavState{At: Pointer{float64(x), float64(y)}, Moves: uint(mv), Down: down != 0}
	for i := 0; i < c; i++ {
		st.Clicks = append(st.Clicks, Pointer{float64(cx[i]), float64(cy[i])})
	}
	if pressed != 0 {
		st.Press = &Pointer{float64(px), float64(py)}
	}
	return st
}

// SetPadDouble sets a double property of e's pad (e.g. "sink_2" "alpha").
func (e *Element) SetPadDouble(pad, name string, v float64) bool {
	cp, cn := C.CString(pad), C.CString(name)
	defer C.free(unsafe.Pointer(cp))
	defer C.free(unsafe.Pointer(cn))
	return C.blite_pad_set_double(e.p, cp, cn, C.double(v)) == 1
}

// SendMouse makes sink send a pointer move (or a left-button release, a
// click) upstream, as its window would (tests).
func (e *Element) SendMouse(click bool, x, y float64) bool {
	r := C.int(0)
	if click {
		r = 1
	}
	return C.blite_send_mouse(e.p, r, C.double(x), C.double(y)) == 1
}

// SendPress makes sink send a left-button press upstream (tests).
func (e *Element) SendPress(x, y float64) bool {
	return C.blite_send_mouse(e.p, 2, C.double(x), C.double(y)) == 1
}

// SendButton hands a pointer button press or release (button 0: a move) at
// x, y in the pixels of the sink's window to the sink (a GstNavigation), which sends it upstream
// in video pixels as if it had seen it. xvimagesink and ximagesink ask X for
// moves but not for clicks on a window they were given (X lets one client
// take them), so whoever owns the window passes them on. False if e can't.
func (e *Element) SendButton(press bool, button int, x, y float64) bool {
	p := C.int(0)
	if press {
		p = 1
	}
	return C.blite_nav_button(e.p, p, C.int(button), C.double(x), C.double(y)) == 1
}
