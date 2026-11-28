#include <dispatch/dispatch.h>
#import <Cocoa/Cocoa.h>

extern void ysMainThreadCallback(void *ctx);

// ysDispatchToMain schedules ctx on the main queue. AppKit (NSStatusBar and
// friends) is main-thread only, and Wails owns that run loop, so the tray has
// to hop onto it rather than starting an NSApp loop of its own.
void ysDispatchToMain(void *ctx) {
    dispatch_async_f(dispatch_get_main_queue(), ctx, ysMainThreadCallback);
}

// Menu-bar-only app: no Dock icon and no "running" dot under it. The window
// still shows/hides normally and the status item stays available.
void ysSetAccessoryPolicy(void) {
    [NSApp setActivationPolicy:NSApplicationActivationPolicyAccessory];
}

// Accessory apps are not activated by showing a window; pull the app forward
// explicitly when the status item asks for the window back.
void ysActivateIgnoringOtherApps(void) {
    [NSApp activateIgnoringOtherApps:YES];
}
