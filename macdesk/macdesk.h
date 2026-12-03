// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

// C interface to the Objective-C side of macdesk.

#include <stdint.h>

char *macdesk_start(int fps);
void macdesk_stop(void);
int macdesk_frame(uint8_t *dst, int dstCap, int *w, int *h, int *rects, int maxRects, int *nrects, char **errOut);
void macdesk_key(int keycode, int down);
void macdesk_unicode(uint16_t ch, int down);
void macdesk_mouse(double x, double y, int move, int button, int down, int wheel, int hwheel);
long macdesk_clip_seq(void);
char *macdesk_clip_text(void);
long macdesk_clip_set(const char *text);
int macdesk_has_permissions(int *screen, int *accessibility);
int macdesk_cursor(uint8_t *buf, int cap, int *w, int *h, int *hotX, int *hotY, double *x, double *y);
int macdesk_audio(uint8_t *dst, int cap);
