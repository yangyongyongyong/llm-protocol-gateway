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
@property (nonatomic, strong) NSStatusItem *statusItem;
@property (nonatomic, strong) NSMenu *statusMenu;
@property (nonatomic, copy) NSString *currentURL;
@property (nonatomic, assign) BOOL menuBarMode;
@property (nonatomic, assign) NSRect floatingFrame;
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
		self.floatingFrame = frame;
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

- (void)ensureWebViewLoadedWithURL:(NSString *)url {
	if (url.length > 0 && ![url isEqualToString:self.currentURL]) {
		self.currentURL = url;
		NSURLRequest *req = [NSURLRequest requestWithURL:[NSURL URLWithString:url]];
		[self.webView loadRequest:req];
	}
}

- (void)showFloatingWithURL:(NSString *)url hasPos:(BOOL)hasPos x:(double)x y:(double)y {
	if (!self.panel) {
		return;
	}
	// 菜单栏模式为了保持 WKWebView 存活会把面板缩成 1x1 透明窗口；
	// 切回自由悬浮前从 floatingFrame 恢复尺寸，避免沿用 1x1 尺寸。
	NSRect saved = self.floatingFrame;
	CGFloat w = saved.size.width >= 140.0 ? saved.size.width : 380.0;
	CGFloat h = saved.size.height >= 42.0 ? saved.size.height : 62.0;
	[self.panel orderOut:nil];
	self.menuBarMode = NO;
	if (self.statusItem) {
		self.statusItem.visible = NO;
	}
	NSRect frame;
	BOOL restored = hasPos && [self isPointVisibleOnAnyScreen:NSMakePoint(x, y) width:w height:h];
	if (restored) {
		frame = NSMakeRect(x, y, w, h);
	} else {
		// 没有保存坐标，或显示器布局变化导致原坐标已不可见：回到默认右上角。
		frame = [self defaultFrameForWidth:w height:h];
	}
	[self.panel setIgnoresMouseEvents:NO];
	[self.panel setAlphaValue:1.0];
	[self.panel setFrame:frame display:NO];
	[self.panel setMovableByWindowBackground:YES];
	[self ensureWebViewLoadedWithURL:url];
	[self.panel orderFrontRegardless];
}

- (void)appendMenuItemToMenu:(NSMenu *)menu title:(NSString *)title actionName:(NSString *)actionName {
	NSMenuItem *item = [[NSMenuItem alloc] initWithTitle:title action:@selector(handleMenuAction:) keyEquivalent:@""];
	item.target = self;
	item.representedObject = actionName;
	[menu addItem:item];
}

- (void)ensureStatusItem {
	if (self.statusItem) {
		return;
	}
	NSStatusItem *item = [[NSStatusBar systemStatusBar] statusItemWithLength:NSVariableStatusItemLength];
	item.autosaveName = @"com.luca.llm-protocol-gateway.widget";
	if (item.button) {
		item.button.image = nil;
		item.button.imagePosition = NSNoImage;
		item.button.toolTip = @"LLM Protocol Gateway · 桌面 Mini 悬浮条";
		[item.button setAccessibilityLabel:@"LLM Protocol Gateway Mini 悬浮条"];
	}
	NSMenu *menu = [[NSMenu alloc] initWithTitle:@"LLM Protocol Gateway"];
	[menu setAutoenablesItems:NO];
	[self appendMenuItemToMenu:menu title:@"打开控制台" actionName:@"openConsole"];
	[self appendMenuItemToMenu:menu title:@"悬浮条设置" actionName:@"openWidgetSettings"];
	[self appendMenuItemToMenu:menu title:@"切回自由悬浮" actionName:@"setFloatingMode"];
	[menu addItem:[NSMenuItem separatorItem]];
	[self appendMenuItemToMenu:menu title:@"隐藏悬浮条" actionName:@"hideWidget"];
	item.menu = menu;
	self.statusItem = item;
	self.statusMenu = menu;
}

- (void)updateMenuBarTitle:(NSString *)text tooltip:(NSString *)tooltip {
	if (!self.statusItem || !self.statusItem.button) {
		return;
	}
	NSString *clean = [text stringByTrimmingCharactersInSet:[NSCharacterSet whitespaceAndNewlineCharacterSet]];
	if (clean.length == 0) {
		clean = @"LLM Gateway";
	}
	NSFont *font = [NSFont monospacedDigitSystemFontOfSize:12 weight:NSFontWeightMedium];
	NSDictionary *attrs = @{
		NSFontAttributeName: font,
		NSForegroundColorAttributeName: [NSColor labelColor],
	};
	self.statusItem.button.attributedTitle = [[NSAttributedString alloc] initWithString:clean attributes:attrs];
	self.statusItem.button.toolTip = tooltip.length > 0 ? tooltip : clean;
	[self.statusItem.button setAccessibilityLabel:clean];
	[self.statusItem.button setNeedsDisplay:YES];
}

- (void)showMenuBarWithURL:(NSString *)url {
	// 切到菜单栏前保存自由悬浮位置与尺寸，之后切回时可原位恢复。
	if (!self.menuBarMode && self.panel) {
		NSRect current = [self.panel frame];
		if (current.size.width >= 140.0 && current.size.height >= 42.0) {
			self.floatingFrame = current;
		}
	}
	self.menuBarMode = YES;
	[self ensureStatusItem];
	[self ensureWebViewLoadedWithURL:url];
	[self updateMenuBarTitle:@"LLM Gateway" tooltip:@"LLM Protocol Gateway · 正在同步最新调用"];
	self.statusItem.visible = YES;
	if (self.panel) {
		// NSWindow orderOut 可能让 WKWebView 暂停渲染/定时器；保留一个 1x1、
		// 忽略鼠标事件且几乎全透明的窗口在屏，确保 SSE 与菜单栏标题持续更新。
		NSScreen *screen = [NSScreen mainScreen];
		NSRect vis = screen ? [screen visibleFrame] : NSMakeRect(0, 0, 1440, 900);
		[self.panel setIgnoresMouseEvents:YES];
		[self.panel setAlphaValue:0.01];
		[self.panel setFrame:NSMakeRect(vis.origin.x, vis.origin.y, 1.0, 1.0) display:NO];
		[self.panel orderFrontRegardless];
	}
}

- (void)hideAll {
	if (self.statusItem) {
		self.statusItem.visible = NO;
	}
	if (self.panel) {
		[self.panel orderOut:nil];
	}
}

- (void)resizeWidth:(double)width height:(double)height {
	if (!self.panel || self.menuBarMode) {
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
	self.floatingFrame = next;
}

- (void)windowDidMove:(NSNotification *)notification {
	if (!self.panel || self.menuBarMode || ![self.panel isVisible]) {
		return;
	}
	NSPoint origin = [self.panel frame].origin;
	goWidgetDidMove(origin.x, origin.y);
}

- (void)handleMenuAction:(NSMenuItem *)sender {
	NSString *action = [sender representedObject];
	if ([action isKindOfClass:[NSString class]]) {
		goWidgetAction((char *)[action UTF8String]);
	}
}

- (void)userContentController:(WKUserContentController *)userContentController
      didReceiveScriptMessage:(WKScriptMessage *)message {
	if (![message.body isKindOfClass:[NSDictionary class]]) {
		return;
	}
	NSDictionary *dict = (NSDictionary *)message.body;
	NSString *type = [dict objectForKey:@"type"];
	if ([type isEqualToString:@"resize"]) {
		if (self.menuBarMode) {
			return;
		}
		NSNumber *w = [dict objectForKey:@"width"];
		NSNumber *h = [dict objectForKey:@"height"];
		if ([w isKindOfClass:[NSNumber class]] && [h isKindOfClass:[NSNumber class]]) {
			[self resizeWidth:[w doubleValue] height:[h doubleValue]];
		}
		return;
	}
	if ([type isEqualToString:@"menuBarUpdate"]) {
		NSString *text = [dict objectForKey:@"text"];
		NSString *tooltip = [dict objectForKey:@"tooltip"];
		if ([text isKindOfClass:[NSString class]] && self.menuBarMode) {
			[self updateMenuBarTitle:text tooltip:([tooltip isKindOfClass:[NSString class]] ? tooltip : text)];
		}
		return;
	}
	if ([type isKindOfClass:[NSString class]]) {
		goWidgetAction((char *)[type UTF8String]);
	}
}

- (void)destroyPanel {
	if (self.statusItem) {
		[[NSStatusBar systemStatusBar] removeStatusItem:self.statusItem];
		self.statusItem = nil;
		self.statusMenu = nil;
	}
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

void lpgWidgetShowFloating(const char *urlCStr, int hasPos, double x, double y) {
	NSString *url = urlCStr ? [NSString stringWithUTF8String:urlCStr] : @"";
	dispatch_async(dispatch_get_main_queue(), ^{
		@autoreleasepool {
			if (!gWidgetController) {
				gWidgetController = [[LPGWidgetController alloc] init];
			}
			[gWidgetController showFloatingWithURL:url hasPos:(hasPos != 0) x:x y:y];
		}
	});
}

void lpgWidgetShowMenuBar(const char *urlCStr) {
	NSString *url = urlCStr ? [NSString stringWithUTF8String:urlCStr] : @"";
	dispatch_async(dispatch_get_main_queue(), ^{
		@autoreleasepool {
			if (!gWidgetController) {
				gWidgetController = [[LPGWidgetController alloc] init];
			}
			[gWidgetController showMenuBarWithURL:url];
		}
	});
}

void lpgWidgetHide(void) {
	dispatch_async(dispatch_get_main_queue(), ^{
		@autoreleasepool {
			if (gWidgetController) {
				[gWidgetController hideAll];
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
