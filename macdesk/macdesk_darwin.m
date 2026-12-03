// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

//go:build darwin && cgo

// Objective-C side of macdesk: ScreenCaptureKit capture, CGEvent input
// and NSPasteboard clipboard access, exposed as plain C functions.

#import <AppKit/AppKit.h>
#import <CoreGraphics/CoreGraphics.h>
#import <ScreenCaptureKit/ScreenCaptureKit.h>
#include <pthread.h>
#include <stdlib.h>
#include <string.h>

#include "macdesk.h"

// Latest captured frame (BGRA, tightly packed) and the regions that
// changed since the Go side last copied it.
static pthread_mutex_t mu = PTHREAD_MUTEX_INITIALIZER;
static uint8_t *frame;
static int frameW, frameH;
static int frameReady;
static int stopped;
static char stopReason[256];
#define MAX_DIRTY 512
static int dirty[MAX_DIRTY][4]; // x, y, w, h
static int ndirty;
static int dirtyAll = 1;

// Captured system audio as interleaved 16-bit stereo PCM at 48 kHz,
// at most one second of it (older audio is dropped).
#define AUDIO_CAP (48000 * 4)
static uint8_t audioBuf[AUDIO_CAP];
static int audioLen;

static SCStream *stream;
static dispatch_queue_t queue, audioQueue;

static void addDirty(int x, int y, int w, int h) {
	if (dirtyAll) {
		return;
	}
	if (ndirty == MAX_DIRTY) {
		dirtyAll = 1;
		return;
	}
	dirty[ndirty][0] = x;
	dirty[ndirty][1] = y;
	dirty[ndirty][2] = w;
	dirty[ndirty][3] = h;
	ndirty++;
}

@interface MacdeskOutput : NSObject <SCStreamOutput, SCStreamDelegate>
@end

@implementation MacdeskOutput
- (void)stream:(SCStream *)s didOutputSampleBuffer:(CMSampleBufferRef)sb ofType:(SCStreamOutputType)type {
	if (type == SCStreamOutputTypeAudio) {
		[self handleAudio:sb];
		return;
	}
	if (type != SCStreamOutputTypeScreen) {
		return;
	}
	CFArrayRef atts = CMSampleBufferGetSampleAttachmentsArray(sb, false);
	if (!atts || CFArrayGetCount(atts) == 0) {
		return;
	}
	NSDictionary *att = (__bridge NSDictionary *)CFArrayGetValueAtIndex(atts, 0);
	NSNumber *status = att[SCStreamFrameInfoStatus];
	if (!status || status.integerValue != SCFrameStatusComplete) {
		return; // idle or blank frames carry no new pixels
	}
	CVPixelBufferRef pb = CMSampleBufferGetImageBuffer(sb);
	if (!pb) {
		return;
	}
	CVPixelBufferLockBaseAddress(pb, kCVPixelBufferLock_ReadOnly);
	int w = (int)CVPixelBufferGetWidth(pb);
	int h = (int)CVPixelBufferGetHeight(pb);
	size_t stride = CVPixelBufferGetBytesPerRow(pb);
	const uint8_t *base = CVPixelBufferGetBaseAddress(pb);
	NSArray *rects = att[SCStreamFrameInfoDirtyRects];

	pthread_mutex_lock(&mu);
	int full = 0;
	if (frameW != w || frameH != h || !frame) {
		free(frame);
		frame = malloc((size_t)w * h * 4);
		frameW = w;
		frameH = h;
		dirtyAll = 1;
		full = 1;
	}
	if (full || !rects) {
		for (int y = 0; y < h; y++) {
			memcpy(frame + (size_t)y * w * 4, base + y * stride, (size_t)w * 4);
		}
		dirtyAll = 1;
	} else {
		for (NSDictionary *d in rects) {
			CGRect r;
			if (!CGRectMakeWithDictionaryRepresentation((__bridge CFDictionaryRef)d, &r)) {
				continue;
			}
			int x0 = (int)floor(r.origin.x), y0 = (int)floor(r.origin.y);
			int x1 = (int)ceil(r.origin.x + r.size.width), y1 = (int)ceil(r.origin.y + r.size.height);
			if (x0 < 0) x0 = 0;
			if (y0 < 0) y0 = 0;
			if (x1 > w) x1 = w;
			if (y1 > h) y1 = h;
			if (x0 >= x1 || y0 >= y1) {
				continue;
			}
			for (int y = y0; y < y1; y++) {
				memcpy(frame + ((size_t)y * w + x0) * 4, base + y * stride + (size_t)x0 * 4, (size_t)(x1 - x0) * 4);
			}
			addDirty(x0, y0, x1 - x0, y1 - y0);
		}
	}
	frameReady = 1;
	pthread_mutex_unlock(&mu);
	CVPixelBufferUnlockBaseAddress(pb, kCVPixelBufferLock_ReadOnly);
}

static int16_t toS16(float f) {
	if (f >= 1.0f) {
		return 32767;
	}
	if (f <= -1.0f) {
		return -32768;
	}
	return (int16_t)(f * 32767.0f);
}

- (void)handleAudio:(CMSampleBufferRef)sb {
	CMFormatDescriptionRef fd = CMSampleBufferGetFormatDescription(sb);
	const AudioStreamBasicDescription *asbd = fd ? CMAudioFormatDescriptionGetStreamBasicDescription(fd) : NULL;
	if (!asbd || asbd->mFormatID != kAudioFormatLinearPCM || !(asbd->mFormatFlags & kAudioFormatFlagIsFloat) || asbd->mBitsPerChannel != 32) {
		return;
	}
	int channels = (int)asbd->mChannelsPerFrame;
	int nonInterleaved = (asbd->mFormatFlags & kAudioFormatFlagIsNonInterleaved) != 0;
	CMItemCount frames = CMSampleBufferGetNumSamples(sb);
	if (channels < 1 || frames <= 0) {
		return;
	}
	size_t ablSize = 0;
	if (CMSampleBufferGetAudioBufferListWithRetainedBlockBuffer(sb, &ablSize, NULL, 0, NULL, NULL, kCMSampleBufferFlag_AudioBufferList_Assure16ByteAlignment, NULL) != noErr || ablSize == 0) {
		return;
	}
	AudioBufferList *list = malloc(ablSize);
	CMBlockBufferRef block = NULL;
	if (CMSampleBufferGetAudioBufferListWithRetainedBlockBuffer(sb, NULL, list, ablSize, NULL, NULL,
		kCMSampleBufferFlag_AudioBufferList_Assure16ByteAlignment, &block) != noErr) {
		free(list);
		return;
	}
	const float *left, *right;
	int step;
	if (nonInterleaved) {
		left = list->mBuffers[0].mData;
		right = list->mNumberBuffers > 1 ? list->mBuffers[1].mData : left;
		step = 1;
	} else {
		left = list->mBuffers[0].mData;
		right = channels > 1 ? left + 1 : left;
		step = channels;
	}
	pthread_mutex_lock(&mu);
	int need = (int)frames * 4;
	if (need > AUDIO_CAP) {
		need = AUDIO_CAP;
		frames = AUDIO_CAP / 4;
	}
	if (audioLen + need > AUDIO_CAP) {
		int drop = audioLen + need - AUDIO_CAP;
		memmove(audioBuf, audioBuf + drop, audioLen - drop);
		audioLen -= drop;
	}
	int16_t *out = (int16_t *)(audioBuf + audioLen);
	for (CMItemCount i = 0; i < frames; i++) {
		out[i * 2] = toS16(left[i * step]);
		out[i * 2 + 1] = toS16(right[i * step]);
	}
	audioLen += need;
	pthread_mutex_unlock(&mu);
	CFRelease(block);
	free(list);
}

- (void)stream:(SCStream *)s didStopWithError:(NSError *)error {
	pthread_mutex_lock(&mu);
	stopped = 1;
	snprintf(stopReason, sizeof(stopReason), "%s", error.localizedDescription.UTF8String ?: "unknown");
	pthread_mutex_unlock(&mu);
}
@end

static MacdeskOutput *output;

static char *errString(NSError *e, const char *what) {
	char buf[512];
	snprintf(buf, sizeof(buf), "%s: %s", what, e ? e.localizedDescription.UTF8String : "unknown error");
	return strdup(buf);
}

char *macdesk_start(int fps) {
	@autoreleasepool {
		__block SCShareableContent *content = nil;
		__block NSError *err = nil;
		dispatch_semaphore_t sem = dispatch_semaphore_create(0);
		[SCShareableContent getShareableContentWithCompletionHandler:^(SCShareableContent *c, NSError *e) {
			content = c;
			err = e;
			dispatch_semaphore_signal(sem);
		}];
		dispatch_semaphore_wait(sem, DISPATCH_TIME_FOREVER);
		if (!content) {
			return errString(err, "getting shareable content (is Screen Recording permission granted?)");
		}
		SCDisplay *display = nil;
		CGDirectDisplayID mainID = CGMainDisplayID();
		for (SCDisplay *d in content.displays) {
			if (d.displayID == mainID) {
				display = d;
			}
		}
		if (!display) {
			display = content.displays.firstObject;
		}
		if (!display) {
			return strdup("no displays");
		}
		SCContentFilter *filter = [[SCContentFilter alloc] initWithDisplay:display excludingWindows:@[]];
		SCStreamConfiguration *cfg = [[SCStreamConfiguration alloc] init];
		// Capture at the display's point size: mouse coordinates then map
		// directly to global display coordinates.
		cfg.width = display.width;
		cfg.height = display.height;
		cfg.pixelFormat = kCVPixelFormatType_32BGRA;
		cfg.showsCursor = NO;
		cfg.minimumFrameInterval = CMTimeMake(1, fps);
		cfg.queueDepth = 4;
		cfg.capturesAudio = YES;
		cfg.sampleRate = 48000;
		cfg.channelCount = 2;
		cfg.excludesCurrentProcessAudio = YES;

		output = [[MacdeskOutput alloc] init];
		queue = dispatch_queue_create("macdesk.capture", DISPATCH_QUEUE_SERIAL);
		stream = [[SCStream alloc] initWithFilter:filter configuration:cfg delegate:output];
		if (![stream addStreamOutput:output type:SCStreamOutputTypeScreen sampleHandlerQueue:queue error:&err]) {
			return errString(err, "adding stream output");
		}
		audioQueue = dispatch_queue_create("macdesk.audio", DISPATCH_QUEUE_SERIAL);
		if (![stream addStreamOutput:output type:SCStreamOutputTypeAudio sampleHandlerQueue:audioQueue error:&err]) {
			return errString(err, "adding audio output");
		}
		__block NSError *startErr = nil;
		[stream startCaptureWithCompletionHandler:^(NSError *e) {
			startErr = e;
			dispatch_semaphore_signal(sem);
		}];
		dispatch_semaphore_wait(sem, DISPATCH_TIME_FOREVER);
		if (startErr) {
			return errString(startErr, "starting capture (is Screen Recording permission granted?)");
		}
		return NULL;
	}
}

void macdesk_stop(void) {
	@autoreleasepool {
		if (!stream) {
			return;
		}
		dispatch_semaphore_t sem = dispatch_semaphore_create(0);
		[stream stopCaptureWithCompletionHandler:^(NSError *e) {
			dispatch_semaphore_signal(sem);
		}];
		dispatch_semaphore_wait(sem, dispatch_time(DISPATCH_TIME_NOW, 2 * NSEC_PER_SEC));
		stream = nil;
	}
}

int macdesk_frame(uint8_t *dst, int dstCap, int *w, int *h, int *rects, int maxRects, int *nrects, char **errOut) {
	pthread_mutex_lock(&mu);
	if (stopped) {
		*errOut = strdup(stopReason);
		pthread_mutex_unlock(&mu);
		return -1;
	}
	if (!frameReady) {
		pthread_mutex_unlock(&mu);
		return 0; // no frame yet
	}
	*w = frameW;
	*h = frameH;
	size_t need = (size_t)frameW * frameH * 4;
	if ((size_t)dstCap < need) {
		pthread_mutex_unlock(&mu);
		return 2; // caller must grow dst
	}
	int all = dirtyAll || ndirty > maxRects;
	if (all) {
		memcpy(dst, frame, need);
		*nrects = -1;
	} else {
		for (int i = 0; i < ndirty; i++) {
			int x = dirty[i][0], y = dirty[i][1], rw = dirty[i][2], rh = dirty[i][3];
			for (int yy = y; yy < y + rh; yy++) {
				memcpy(dst + ((size_t)yy * frameW + x) * 4, frame + ((size_t)yy * frameW + x) * 4, (size_t)rw * 4);
			}
			memcpy(rects + i * 4, dirty[i], sizeof(dirty[i]));
		}
		*nrects = ndirty;
	}
	ndirty = 0;
	dirtyAll = 0;
	pthread_mutex_unlock(&mu);
	return 1;
}

// macdesk_audio moves up to cap bytes of captured audio into dst and
// returns the number of bytes moved.
int macdesk_audio(uint8_t *dst, int cap) {
	pthread_mutex_lock(&mu);
	int n = audioLen < cap ? audioLen : cap;
	memcpy(dst, audioBuf, n);
	memmove(audioBuf, audioBuf + n, audioLen - n);
	audioLen -= n;
	pthread_mutex_unlock(&mu);
	return n;
}

// Input.

static int buttons;        // bitmask of pressed buttons: 1 left, 2 right, 4 other
static CGEventFlags mods;  // modifier keys we've pressed
static double lastClickTime;
static int lastClickButton = -1;
static CGPoint lastClickPos;
static int clickState;

static CGEventFlags modFlag(int keycode) {
	switch (keycode) {
	case 0x38: case 0x3C: return kCGEventFlagMaskShift;
	case 0x3B: case 0x3E: return kCGEventFlagMaskControl;
	case 0x3A: case 0x3D: return kCGEventFlagMaskAlternate;
	case 0x37: case 0x36: return kCGEventFlagMaskCommand;
	}
	return 0;
}

void macdesk_key(int keycode, int down) {
	CGEventFlags f = modFlag(keycode);
	if (f) {
		if (down) {
			mods |= f;
		} else {
			mods &= ~f;
		}
	}
	CGEventRef ev = CGEventCreateKeyboardEvent(NULL, (CGKeyCode)keycode, down ? true : false);
	if (!ev) {
		return;
	}
	CGEventSetFlags(ev, mods);
	CGEventPost(kCGHIDEventTap, ev);
	CFRelease(ev);
}

void macdesk_unicode(uint16_t ch, int down) {
	CGEventRef ev = CGEventCreateKeyboardEvent(NULL, 0, down ? true : false);
	if (!ev) {
		return;
	}
	UniChar c = ch;
	CGEventKeyboardSetUnicodeString(ev, 1, &c);
	CGEventPost(kCGHIDEventTap, ev);
	CFRelease(ev);
}

static CGPoint lastPos;

void macdesk_mouse(double x, double y, int move, int button, int down, int wheel, int hwheel) {
	if (move) {
		lastPos = CGPointMake(x, y);
	}
	CGPoint p = lastPos;
	if (wheel || hwheel) {
		// RDP: 120 per notch, positive away from the user (scroll up) and
		// to the right; CG: positive up and to the left.
		CGEventRef ev = CGEventCreateScrollWheelEvent(NULL, kCGScrollEventUnitLine, 2, wheel / 40, -hwheel / 40);
		if (ev) {
			CGEventPost(kCGHIDEventTap, ev);
			CFRelease(ev);
		}
		return;
	}
	CGEventType type;
	CGMouseButton cgButton = kCGMouseButtonLeft;
	int bit = 0;
	if (button) {
		switch (button) {
		case 1: cgButton = kCGMouseButtonLeft; bit = 1; type = down ? kCGEventLeftMouseDown : kCGEventLeftMouseUp; break;
		case 2: cgButton = kCGMouseButtonRight; bit = 2; type = down ? kCGEventRightMouseDown : kCGEventRightMouseUp; break;
		default: cgButton = kCGMouseButtonCenter; bit = 4; type = down ? kCGEventOtherMouseDown : kCGEventOtherMouseUp; break;
		}
		if (down) {
			buttons |= bit;
			// macOS recognizes double clicks from the click state field.
			double now = CFAbsoluteTimeGetCurrent();
			if (button == lastClickButton && now - lastClickTime < 0.5 &&
			    fabs(p.x - lastClickPos.x) < 5 && fabs(p.y - lastClickPos.y) < 5) {
				clickState++;
			} else {
				clickState = 1;
			}
			lastClickTime = now;
			lastClickButton = button;
			lastClickPos = p;
		} else {
			buttons &= ~bit;
		}
	} else if (buttons & 1) {
		type = kCGEventLeftMouseDragged;
	} else if (buttons & 2) {
		type = kCGEventRightMouseDragged;
		cgButton = kCGMouseButtonRight;
	} else if (buttons & 4) {
		type = kCGEventOtherMouseDragged;
		cgButton = kCGMouseButtonCenter;
	} else {
		type = kCGEventMouseMoved;
	}
	CGEventRef ev = CGEventCreateMouseEvent(NULL, type, p, cgButton);
	if (!ev) {
		return;
	}
	if (button) {
		CGEventSetIntegerValueField(ev, kCGMouseEventClickState, clickState);
		if (button > 2) {
			CGEventSetIntegerValueField(ev, kCGMouseEventButtonNumber, button == 3 ? 2 : button - 1);
		}
	}
	CGEventSetFlags(ev, mods);
	CGEventPost(kCGHIDEventTap, ev);
	CFRelease(ev);
}

// Clipboard.

long macdesk_clip_seq(void) {
	@autoreleasepool {
		return (long)[NSPasteboard generalPasteboard].changeCount;
	}
}

char *macdesk_clip_text(void) {
	@autoreleasepool {
		NSString *s = [[NSPasteboard generalPasteboard] stringForType:NSPasteboardTypeString];
		if (!s) {
			return NULL;
		}
		return strdup(s.UTF8String);
	}
}

long macdesk_clip_set(const char *text) {
	@autoreleasepool {
		NSPasteboard *pb = [NSPasteboard generalPasteboard];
		[pb clearContents];
		[pb setString:[NSString stringWithUTF8String:text] forType:NSPasteboardTypeString];
		return (long)pb.changeCount;
	}
}

int macdesk_has_permissions(int *screen, int *accessibility) {
	*screen = CGPreflightScreenCaptureAccess() ? 1 : 0;
	*accessibility = AXIsProcessTrusted() ? 1 : 0;
	return 0;
}

// Cursor.

// macdesk_cursor reports the cursor position in global display points
// and renders the current system cursor into buf as top-down BGRA with
// straight alpha, at one pixel per point to match the captured frames.
// It returns 1 if buf holds a shape, 0 if there is no cursor image and
// 2 if buf is too small for *w x *h.
int macdesk_cursor(uint8_t *buf, int cap, int *w, int *h, int *hotX, int *hotY, double *x, double *y) {
	@autoreleasepool {
		CGEventRef ev = CGEventCreate(NULL);
		if (ev) {
			CGPoint p = CGEventGetLocation(ev);
			*x = p.x;
			*y = p.y;
			CFRelease(ev);
		}
		NSCursor *cur = [NSCursor currentSystemCursor];
		NSImage *img = cur.image;
		if (!img) {
			return 0;
		}
		int cw = (int)ceil(img.size.width), ch = (int)ceil(img.size.height);
		if (cw <= 0 || ch <= 0) {
			return 0;
		}
		*w = cw;
		*h = ch;
		*hotX = (int)cur.hotSpot.x;
		*hotY = (int)cur.hotSpot.y;
		if (cap < cw * ch * 4) {
			return 2;
		}
		memset(buf, 0, (size_t)cw * ch * 4);
		CGColorSpaceRef cs = CGColorSpaceCreateDeviceRGB();
		CGContextRef ctx = CGBitmapContextCreate(buf, cw, ch, 8, cw * 4, cs,
			kCGImageAlphaPremultipliedFirst | kCGBitmapByteOrder32Little);
		CGColorSpaceRelease(cs);
		if (!ctx) {
			return 0;
		}
		NSRect r = NSMakeRect(0, 0, cw, ch);
		CGImageRef cg = [img CGImageForProposedRect:&r context:nil hints:nil];
		if (!cg) {
			CGContextRelease(ctx);
			return 0;
		}
		CGContextSetInterpolationQuality(ctx, kCGInterpolationHigh);
		CGContextDrawImage(ctx, CGRectMake(0, 0, cw, ch), cg);
		CGContextRelease(ctx);
		// Bitmap contexts are top-down in memory; undo premultiplication.
		for (int i = 0; i < cw * ch; i++) {
			uint8_t *px = buf + i * 4;
			int a = px[3];
			if (a != 0 && a != 255) {
				px[0] = (uint8_t)MIN(255, px[0] * 255 / a);
				px[1] = (uint8_t)MIN(255, px[1] * 255 / a);
				px[2] = (uint8_t)MIN(255, px[2] * 255 / a);
			}
		}
		return 1;
	}
}
