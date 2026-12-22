//go:build darwin && cgo

#import <Cocoa/Cocoa.h>
#import <WebKit/WebKit.h>
#include <math.h>
#include <stdlib.h>

extern void goWidgetDidMove(double x, double y);
extern void goWidgetAction(char *action);

@interface LPGWidgetWebView : WKWebView
@end

@implementation LPGWidgetWebView
- (BOOL)mouseDownCanMoveWindow {
	return YES;
}
- (BOOL)acceptsFirstMouse:(NSEvent *)event {
	return YES;
}
@end

@interface LPGWidgetPanel : NSPanel
@end

@implementation LPGWidgetPanel
- (BOOL)canBecomeKeyWindow {
	return YES;
}
- (BOOL)canBecomeMainWindow {
	return NO;
}
@end

@interface LPGWidgetController : NSObject <NSWindowDelegate, WKScriptMessageHandler>
@property (nonatomic, strong) LPGWidgetPanel *panel;
@property (nonatomic, strong) LPGWidgetWebView *webView;
@property (nonatomic, copy) NSString *currentURL;
@end

static LPGWidgetController *gWidgetController = nil;

@implementation LPGWidgetController

- (instancetype)init {
	self = [super init];
	if (self) {
		NSRect frame = [self defaultFrameForWidth:380 height:62];
		LPGWidgetPanel *panel = [[LPGWidgetPanel alloc]
			initWithContentRect:frame
			          styleMask:(NSWindowStyleMaskBorderless | NSWindowStyleMaskNonactivatingPanel)
			            backing:NSBackingStoreBuffered
			              defer:NO];
		[panel setLevel:NSFloatingWindowLevel];
		[panel setCollectionBehavior:(NSWindowCollectionBehaviorCanJoinAllSpaces | NSWindowCollectionBehaviorFullScreenAuxiliary)];
		[panel setFloatingPanel:YES];
		[panel setHidesOnDeactivate:NO];
		[panel setOpaque:NO];
		[panel setBackgroundColor:[NSColor clearColor]];
		[panel setHasShadow:NO];
		[panel setMovableByWindowBackground:YES];
		[panel setDelegate:self];

		WKUserContentController *ucc = [[WKUserContentController alloc] init];
		[ucc addScriptMessageHandler:self name:@"lpgWidget"];
		WKWebViewConfiguration *cfg = [[WKWebViewConfiguration alloc] init];
		cfg.userContentController = ucc;

		LPGWidgetWebView *webView = [[LPGWidgetWebView alloc] initWithFrame:NSMakeRect(0, 0, frame.size.width, frame.size.height) configuration:cfg];
		[webView setAutoresizingMask:(NSViewWidthSizable | NSViewHeightSizable)];
		[webView setValue:@NO forKey:@"drawsBackground"];
		[webView setAllowsBackForwardNavigationGestures:NO];

		[panel setContentView:webView];
		self.panel = panel;
		self.webView = webView;
	}
	return self;
}

- (NSRect)defaultFrameForWidth:(CGFloat)w height:(CGFloat)h {
	NSScreen *screen = [NSScreen mainScreen];
	NSRect vis = screen ? [screen visibleFrame] : NSMakeRect(0, 0, 1440, 900);
	CGFloat x = NSMaxX(vis) - w - 20.0;
	CGFloat y = NSMaxY(vis) - h - 14.0;
	return NSMakeRect(x, y, w, h);
}

- (BOOL)isPointVisibleOnAnyScreen:(NSPoint)pt width:(CGFloat)w height:(CGFloat)h {
	NSRect target = NSMakeRect(pt.x, pt.y, w, h);
	for (NSScreen *screen in [NSScreen screens]) {
		NSRect inter = NSIntersectionRect([screen visibleFrame], target);
		if (inter.size.width >= 48.0 && inter.size.height >= 24.0) {
			return YES;
		}
	}
	return NO;
}

- (void)showWithURL:(NSString *)url hasPos:(BOOL)hasPos x:(double)x y:(double)y {
	if (!self.panel) {
		return;
	}
	NSRect frame = [self.panel frame];
	if (hasPos && [self isPointVisibleOnAnyScreen:NSMakePoint(x, y) width:frame.size.width height:frame.size.height]) {
		[self.panel setFrameOrigin:NSMakePoint(x, y)];
	} else if (!hasPos) {
		NSRect def = [self defaultFrameForWidth:frame.size.width height:frame.size.height];
		[self.panel setFrameOrigin:def.origin];
	}
	if (url.length > 0 && ![url isEqualToString:self.currentURL]) {
		self.currentURL = url;
		NSURLRequest *req = [NSURLRequest requestWithURL:[NSURL URLWithString:url]];
		[self.webView loadRequest:req];
	}
	[self.panel orderFrontRegardless];
}

- (void)hidePanel {
	if (self.panel) {
		[self.panel orderOut:nil];
	}
}

- (void)resizeWidth:(double)width height:(double)height {
	if (!self.panel) {
		return;
	}
	CGFloat w = MAX(140.0, MIN(920.0, width));
	CGFloat h = MAX(42.0, MIN(160.0, height));
	NSRect frame = [self.panel frame];
	if (fabs(frame.size.width - w) < 1.0 && fabs(frame.size.height - h) < 1.0) {
		return;
	}
	CGFloat right = NSMaxX(frame);
	CGFloat top = NSMaxY(frame);
	NSRect next = NSMakeRect(right - w, top - h, w, h);
	if (![self isPointVisibleOnAnyScreen:next.origin width:w height:h]) {
		next = [self defaultFrameForWidth:w height:h];
	}
	[self.panel setFrame:next display:YES];
}

- (void)windowDidMove:(NSNotification *)notification {
	if (!self.panel || ![self.panel isVisible]) {
		return;
	}
	NSPoint origin = [self.panel frame].origin;
	goWidgetDidMove(origin.x, origin.y);
}

- (void)userContentController:(WKUserContentController *)userContentController
      didReceiveScriptMessage:(WKScriptMessage *)message {
	if (![message.body isKindOfClass:[NSDictionary class]]) {
		return;
	}
	NSDictionary *dict = (NSDictionary *)message.body;
	NSString *type = [dict objectForKey:@"type"];
	if ([type isEqualToString:@"resize"]) {
		NSNumber *w = [dict objectForKey:@"width"];
		NSNumber *h = [dict objectForKey:@"height"];
		if ([w isKindOfClass:[NSNumber class]] && [h isKindOfClass:[NSNumber class]]) {
			[self resizeWidth:[w doubleValue] height:[h doubleValue]];
		}
		return;
	}
	if ([type isKindOfClass:[NSString class]]) {
		goWidgetAction((char *)[type UTF8String]);
	}
}

- (void)destroyPanel {
	if (self.webView) {
		[[self.webView configuration].userContentController removeScriptMessageHandlerForName:@"lpgWidget"];
	}
	if (self.panel) {
		[self.panel setDelegate:nil];
		[self.panel close];
		self.panel = nil;
	}
	self.webView = nil;
	self.currentURL = nil;
}

@end

void lpgWidgetShow(const char *urlCStr, int hasPos, double x, double y) {
	NSString *url = urlCStr ? [NSString stringWithUTF8String:urlCStr] : @"";
	dispatch_async(dispatch_get_main_queue(), ^{
		@autoreleasepool {
			if (!gWidgetController) {
				gWidgetController = [[LPGWidgetController alloc] init];
			}
			[gWidgetController showWithURL:url hasPos:(hasPos != 0) x:x y:y];
		}
	});
}

void lpgWidgetHide(void) {
	dispatch_async(dispatch_get_main_queue(), ^{
		@autoreleasepool {
			if (gWidgetController) {
				[gWidgetController hidePanel];
			}
		}
	});
}

void lpgWidgetDestroy(void) {
	dispatch_async(dispatch_get_main_queue(), ^{
		@autoreleasepool {
			if (gWidgetController) {
				[gWidgetController destroyPanel];
				gWidgetController = nil;
			}
		}
	});
}
