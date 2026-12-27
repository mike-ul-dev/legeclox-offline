//go:build darwin && cgo

#import <Cocoa/Cocoa.h>
#import <WebKit/WebKit.h>

#include "_cgo_export.h"
#include "mac_window_darwin.h"

static NSString *const kAppName = @"Legend Clover X Offline";
static NSString *const kDownloadName = @"download";

// Menu titles in the order Traditional Chinese, Japanese, English. AppKit translates its own panels but not these.
static NSString *menuTitle(NSString *key, NSString *lang) {
    static NSDictionary<NSString *, NSArray<NSString *> *> *titles;
    static dispatch_once_t once;
    dispatch_once(&once, ^{
        titles = @{
            @"about" : @[ @"關於 %@", @"%@について", @"About %@" ],
            @"hide" : @[ @"隱藏 %@", @"%@を隠す", @"Hide %@" ],
            @"others" : @[ @"隱藏其他", @"ほかを隠す", @"Hide Others" ],
            @"all" : @[ @"顯示全部", @"すべてを表示", @"Show All" ],
            @"quit" : @[ @"結束 %@", @"%@を終了", @"Quit %@" ],
            @"edit" : @[ @"編輯", @"編集", @"Edit" ],
            @"undo" : @[ @"還原", @"取り消す", @"Undo" ],
            @"redo" : @[ @"重做", @"やり直す", @"Redo" ],
            @"cut" : @[ @"剪下", @"カット", @"Cut" ],
            @"copy" : @[ @"拷貝", @"コピー", @"Copy" ],
            @"paste" : @[ @"貼上", @"ペースト", @"Paste" ],
            @"select" : @[ @"全選", @"すべてを選択", @"Select All" ],
            @"window" : @[ @"視窗", @"ウインドウ", @"Window" ],
            @"minimize" : @[ @"縮到最小", @"しまう", @"Minimize" ],
            @"close" : @[ @"關閉視窗", @"ウインドウを閉じる", @"Close Window" ],
        };
    });
    NSUInteger i = [lang hasPrefix:@"zh"] ? 0 : [lang isEqualToString:@"ja"] ? 1 : 2;
    NSString *title = titles[key][i];
    return [title stringByReplacingOccurrencesOfString:@"%@" withString:kAppName];
}

static BOOL activateProcess(pid_t pid) {
    NSRunningApplication *app = [NSRunningApplication runningApplicationWithProcessIdentifier:pid];
    // Wine becomes a regular app only when the game opens its window.
    if (app == nil || app.terminated || app.activationPolicy != NSApplicationActivationPolicyRegular) {
        return NO;
    }
    [NSApp yieldActivationToApplication:app];
    return [app activateFromApplication:NSRunningApplication.currentApplication options:NSApplicationActivateAllWindows];
}

@interface LegecloLauncher : NSObject <NSApplicationDelegate, NSWindowDelegate, WKNavigationDelegate, WKUIDelegate, WKDownloadDelegate>
@property(nonatomic, strong) NSURL *home;
@property(nonatomic, copy) NSString *lang;
@property(nonatomic) NSSize size;
@property(nonatomic) NSSize minSize;
@property(nonatomic, strong) NSWindow *window;
@property(nonatomic, strong) WKWebView *web;
@property(nonatomic, strong) NSTimer *handoff;
@property(nonatomic, strong) NSMapTable<WKDownload *, NSArray<NSURL *> *> *downloads; // temporary folder, final file
@end

@implementation LegecloLauncher

#pragma mark Application

- (void)applicationDidFinishLaunching:(NSNotification *)note {
    self.downloads = [NSMapTable strongToStrongObjectsMapTable];
    [self buildMenu];
    [self buildWindow];
    [self.web loadRequest:[NSURLRequest requestWithURL:self.home]];
    [self show];
}

- (BOOL)applicationSupportsSecureRestorableState:(NSApplication *)app {
    return YES;
}

- (BOOL)applicationShouldHandleReopen:(NSApplication *)app hasVisibleWindows:(BOOL)visible {
    [self show];
    return NO;
}

- (NSApplicationTerminateReply)applicationShouldTerminate:(NSApplication *)app {
    NSAppleEventDescriptor *event = NSAppleEventManager.sharedAppleEventManager.currentAppleEvent;
    if ([event attributeDescriptorForKeyword:kAEQuitReason] != nil) {
        // Log out, restart or shut down: the game cannot run without the launcher, so end it first.
        legecloGoStopGame();
        return NSTerminateNow;
    }
    if (legecloGoKeepRunning()) {
        [self.window orderOut:nil];
    } else {
        [self stopRunLoop];
    }
    return NSTerminateCancel; // main() finishes the shutdown after the run loop has stopped
}

- (void)stopRunLoop {
    [NSApp stop:nil];
    // stop: only takes effect after the next event.
    [NSApp postEvent:[NSEvent otherEventWithType:NSEventTypeApplicationDefined
                                        location:NSZeroPoint
                                   modifierFlags:0
                                       timestamp:0
                                    windowNumber:0
                                         context:nil
                                         subtype:0
                                           data1:0
                                           data2:0]
             atStart:YES];
}

- (void)buildMenu {
    NSString * (^t)(NSString *) = ^(NSString *key) { return menuTitle(key, self.lang); };
    NSMenu *bar = [NSMenu new];
    NSMenu * (^add)(NSString *) = ^(NSString *title) {
        NSMenuItem *item = [bar addItemWithTitle:title action:nil keyEquivalent:@""];
        item.submenu = [[NSMenu alloc] initWithTitle:title];
        return item.submenu;
    };

    NSMenu *app = add(kAppName);
    [app addItemWithTitle:t(@"about") action:@selector(orderFrontStandardAboutPanel:) keyEquivalent:@""];
    [app addItem:NSMenuItem.separatorItem];
    [app addItemWithTitle:t(@"hide") action:@selector(hide:) keyEquivalent:@"h"];
    [app addItemWithTitle:t(@"others") action:@selector(hideOtherApplications:) keyEquivalent:@"h"].keyEquivalentModifierMask =
        NSEventModifierFlagCommand | NSEventModifierFlagOption;
    [app addItemWithTitle:t(@"all") action:@selector(unhideAllApplications:) keyEquivalent:@""];
    [app addItem:NSMenuItem.separatorItem];
    [app addItemWithTitle:t(@"quit") action:@selector(terminate:) keyEquivalent:@"q"];

    // Without these items the shortcuts do not reach the web page.
    NSMenu *edit = add(t(@"edit"));
    [edit addItemWithTitle:t(@"undo") action:@selector(undo:) keyEquivalent:@"z"];
    [edit addItemWithTitle:t(@"redo") action:@selector(redo:) keyEquivalent:@"Z"];
    [edit addItem:NSMenuItem.separatorItem];
    [edit addItemWithTitle:t(@"cut") action:@selector(cut:) keyEquivalent:@"x"];
    [edit addItemWithTitle:t(@"copy") action:@selector(copy:) keyEquivalent:@"c"];
    [edit addItemWithTitle:t(@"paste") action:@selector(paste:) keyEquivalent:@"v"];
    [edit addItemWithTitle:t(@"select") action:@selector(selectAll:) keyEquivalent:@"a"];

    NSMenu *window = add(t(@"window"));
    [window addItemWithTitle:t(@"minimize") action:@selector(performMiniaturize:) keyEquivalent:@"m"];
    [window addItemWithTitle:t(@"close") action:@selector(performClose:) keyEquivalent:@"w"];

    NSApp.mainMenu = bar;
    NSApp.windowsMenu = window;
}

#pragma mark Window

- (void)buildWindow {
    NSSize screen = NSScreen.mainScreen.visibleFrame.size;
    NSRect frame = NSMakeRect(0, 0, MIN(self.size.width, screen.width - 40), MIN(self.size.height, screen.height - 40));
    self.window = [[NSWindow alloc] initWithContentRect:frame
                                              styleMask:NSWindowStyleMaskTitled | NSWindowStyleMaskClosable |
                                                        NSWindowStyleMaskMiniaturizable | NSWindowStyleMaskResizable
                                                backing:NSBackingStoreBuffered
                                                  defer:NO];
    self.window.title = kAppName;
    self.window.contentMinSize = self.minSize;
    self.window.releasedWhenClosed = NO;
    self.window.delegate = self;
    [self.window center];

    WKWebViewConfiguration *config = [WKWebViewConfiguration new];
    config.websiteDataStore = WKWebsiteDataStore.nonPersistentDataStore; // the page keeps nothing in the browser
    self.web = [[WKWebView alloc] initWithFrame:frame configuration:config];
    self.web.navigationDelegate = self;
    self.web.UIDelegate = self;
    self.web.underPageBackgroundColor = NSColor.windowBackgroundColor;
    self.window.contentView = self.web;
}

- (void)show {
    [self.handoff invalidate];
    self.handoff = nil;
    if (self.window.miniaturized) {
        [self.window deminiaturize:nil];
    }
    [self.window makeKeyAndOrderFront:nil];
    [self.window orderFrontRegardless]; // activation can be refused while another app is in use
    [NSApp activate];
}

- (void)hideForGame:(pid_t)pid {
    [self.window orderOut:nil];
    [self.handoff invalidate];
    // The game needs a few seconds to open its window. Pass the focus on as soon as it does,
    // unless the user has switched to another app in the meantime.
    __block int triesLeft = 240;
    self.handoff = [NSTimer scheduledTimerWithTimeInterval:0.25
                                                   repeats:YES
                                                     block:^(NSTimer *timer) {
                                                         if (--triesLeft <= 0 || !NSApp.isActive || activateProcess(pid)) {
                                                             [timer invalidate];
                                                         }
                                                     }];
}

- (void)wake {
    [self show];
    [self.web evaluateJavaScript:@"window.__legecloOnLauncherWake && window.__legecloOnLauncherWake()" completionHandler:nil];
}

- (BOOL)windowShouldClose:(NSWindow *)window {
    if (legecloGoKeepRunning()) {
        [window orderOut:nil];
    } else {
        [self stopRunLoop];
    }
    return NO;
}

#pragma mark Web page

- (BOOL)isOwnURL:(NSURL *)url {
    if ([url.scheme isEqualToString:@"http"]) {
        return [url.host isEqualToString:self.home.host] && [url.port isEqual:self.home.port];
    }
    return [@[ @"about", @"blob", @"data" ] containsObject:url.scheme ?: @""];
}

- (void)openExternally:(NSURL *)url {
    if ([@[ @"https", @"http", @"mailto" ] containsObject:url.scheme.lowercaseString ?: @""]) {
        [NSWorkspace.sharedWorkspace openURL:url];
    }
}

- (void)webView:(WKWebView *)web didFinishNavigation:(WKNavigation *)navigation {
    legecloGoPageLoaded();
}

- (void)webView:(WKWebView *)web didFailProvisionalNavigation:(WKNavigation *)navigation withError:(NSError *)error {
    // Code 102 of WebKitErrorDomain only means that the response became a download.
    if ([error.domain isEqualToString:@"WebKitErrorDomain"] && error.code == 102) {
        return;
    }
    legecloGoPageFailed((char *)error.localizedDescription.UTF8String);
}

- (void)webViewWebContentProcessDidTerminate:(WKWebView *)web {
    [web loadRequest:[NSURLRequest requestWithURL:self.home]];
}

- (void)webView:(WKWebView *)web
    decidePolicyForNavigationAction:(WKNavigationAction *)action
                    decisionHandler:(void (^)(WKNavigationActionPolicy))decide {
    if (action.shouldPerformDownload) {
        decide(WKNavigationActionPolicyDownload);
    } else if ([self isOwnURL:action.request.URL]) {
        decide(WKNavigationActionPolicyAllow);
    } else {
        decide(WKNavigationActionPolicyCancel);
        [self openExternally:action.request.URL];
    }
}

- (WKWebView *)webView:(WKWebView *)web
    createWebViewWithConfiguration:(WKWebViewConfiguration *)config
               forNavigationAction:(WKNavigationAction *)action
                    windowFeatures:(WKWindowFeatures *)features {
    [self openExternally:action.request.URL];
    return nil;
}

- (void)webView:(WKWebView *)web
    runOpenPanelWithParameters:(WKOpenPanelParameters *)params
              initiatedByFrame:(WKFrameInfo *)frame
             completionHandler:(void (^)(NSArray<NSURL *> *))done {
    NSOpenPanel *panel = [NSOpenPanel openPanel];
    panel.allowsMultipleSelection = params.allowsMultipleSelection;
    panel.canChooseDirectories = params.allowsDirectories;
    [panel beginSheetModalForWindow:self.window
                  completionHandler:^(NSModalResponse response) {
                      done(response == NSModalResponseOK ? panel.URLs : nil);
                  }];
}

#pragma mark Downloads

- (void)webView:(WKWebView *)web
    decidePolicyForNavigationResponse:(WKNavigationResponse *)response
                      decisionHandler:(void (^)(WKNavigationResponsePolicy))decide {
    NSString *disposition = @"";
    if ([response.response isKindOfClass:NSHTTPURLResponse.class]) {
        disposition = [(NSHTTPURLResponse *)response.response valueForHTTPHeaderField:@"Content-Disposition"] ?: @"";
    }
    BOOL attachment = [disposition.lowercaseString hasPrefix:@"attachment"] || !response.canShowMIMEType;
    decide(attachment ? WKNavigationResponsePolicyDownload : WKNavigationResponsePolicyAllow);
}

- (void)webView:(WKWebView *)web navigationAction:(WKNavigationAction *)action didBecomeDownload:(WKDownload *)download {
    download.delegate = self;
}

- (void)webView:(WKWebView *)web navigationResponse:(WKNavigationResponse *)response didBecomeDownload:(WKDownload *)download {
    download.delegate = self;
}

- (void)download:(WKDownload *)download
    decideDestinationUsingResponse:(NSURLResponse *)response
                 suggestedFilename:(NSString *)name
                 completionHandler:(void (^)(NSURL *))done {
    NSSavePanel *panel = [NSSavePanel savePanel];
    panel.nameFieldStringValue = name;
    [panel beginSheetModalForWindow:self.window
                  completionHandler:^(NSModalResponse result) {
                      if (result != NSModalResponseOK || panel.URL == nil) {
                          done(nil);
                          return;
                      }
                      // Replace an existing file only once the new one is complete. That needs a temporary folder on
                      // the same volume, which can be an external disk.
                      NSError *error = nil;
                      NSURL *folder = [NSFileManager.defaultManager URLForDirectory:NSItemReplacementDirectory
                                                                           inDomain:NSUserDomainMask
                                                                  appropriateForURL:panel.URL
                                                                             create:YES
                                                                              error:&error];
                      if (folder == nil) {
                          done(nil);
                          [self presentError:error];
                          return;
                      }
                      [self.downloads setObject:@[ folder, panel.URL ] forKey:download];
                      done([folder URLByAppendingPathComponent:kDownloadName]);
                  }];
}

- (void)downloadDidFinish:(WKDownload *)download {
    NSArray<NSURL *> *files = [self.downloads objectForKey:download];
    [self.downloads removeObjectForKey:download];
    if (files == nil) {
        return;
    }
    NSError *error = nil;
    BOOL saved = [NSFileManager.defaultManager replaceItemAtURL:files[1]
                                                  withItemAtURL:[files[0] URLByAppendingPathComponent:kDownloadName]
                                                 backupItemName:nil
                                                        options:0
                                               resultingItemURL:nil
                                                          error:&error];
    [NSFileManager.defaultManager removeItemAtURL:files[0] error:nil];
    if (!saved) {
        [self presentError:error];
    }
}

- (void)download:(WKDownload *)download didFailWithError:(NSError *)error resumeData:(NSData *)resumeData {
    NSArray<NSURL *> *files = [self.downloads objectForKey:download];
    [self.downloads removeObjectForKey:download];
    if (files != nil) { // nil means that the user cancelled the save panel
        [NSFileManager.defaultManager removeItemAtURL:files[0] error:nil];
        [self presentError:error];
    }
}

- (void)presentError:(NSError *)error {
    [[NSAlert alertWithError:error] beginSheetModalForWindow:self.window completionHandler:nil];
}

@end

static LegecloLauncher *launcher; // set on the main thread before the run loop starts

static void onMain(dispatch_block_t block) {
    dispatch_async(dispatch_get_main_queue(), block);
}

void legecloRunApp(const char *url, const char *lang, int width, int height, int minWidth, int minHeight) {
    @autoreleasepool {
        [NSApplication sharedApplication];
        NSApp.activationPolicy = NSApplicationActivationPolicyRegular;
        launcher = [LegecloLauncher new];
        launcher.home = [NSURL URLWithString:@(url)];
        launcher.lang = @(lang);
        launcher.size = NSMakeSize(width, height);
        launcher.minSize = NSMakeSize(minWidth, minHeight);
        NSApp.delegate = launcher;
        // The game talks to this process while its window is hidden, so App Nap must not slow it down.
        id<NSObject> activity = [NSProcessInfo.processInfo
            beginActivityWithOptions:NSActivityUserInitiatedAllowingIdleSystemSleep
                              reason:@"Serving the offline game"];
        [NSApp run];
        [NSProcessInfo.processInfo endActivity:activity];
        [launcher.window orderOut:nil];
    }
}

void legecloShowError(const char *message) {
    @autoreleasepool {
        [NSApplication sharedApplication];
        NSApp.activationPolicy = NSApplicationActivationPolicyRegular;
        [NSApp activate];
        NSAlert *alert = [NSAlert new];
        alert.alertStyle = NSAlertStyleCritical;
        alert.messageText = kAppName;
        alert.informativeText = @(message);
        [alert runModal];
    }
}

void legecloShow(void) {
    onMain(^{ [launcher show]; });
}

void legecloHideForGame(int pid) {
    onMain(^{
        if (legecloGoGameRunning()) { // it may have ended already
            [launcher hideForGame:pid];
        }
    });
}

void legecloWake(void) {
    onMain(^{
        if (!legecloGoGameRunning()) { // the next game may have started already
            [launcher wake];
        }
    });
}

void legecloQuit(void) {
    onMain(^{ [launcher stopRunLoop]; });
}

int legecloActivate(int pid) {
    __block BOOL ok = NO;
    dispatch_sync(dispatch_get_main_queue(), ^{ ok = activateProcess(pid); });
    return ok;
}

char *legecloPreferredLanguage(void) {
    @autoreleasepool {
        NSString *language = NSLocale.preferredLanguages.firstObject;
        return language ? strdup(language.UTF8String) : NULL;
    }
}
