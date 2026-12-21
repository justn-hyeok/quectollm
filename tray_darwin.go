//go:build darwin && cgo

package main

/*
#cgo CFLAGS: -x objective-c -fblocks
#cgo LDFLAGS: -framework Cocoa -framework WebKit
#include <signal.h>
#include <stdlib.h>
#include <unistd.h>
#import <Cocoa/Cocoa.h>
#import <WebKit/WebKit.h>

@interface QuectoAppDelegate : NSObject <NSApplicationDelegate>
@property(assign) int sidecarGroup;
@end
@implementation QuectoAppDelegate
- (NSApplicationTerminateReply)applicationShouldTerminate:(NSApplication *)sender {
 int group=self.sidecarGroup;
 if (group > 0) {
  kill(-group, SIGTERM);
  for (int i=0; i<60 && kill(-group, 0) == 0; i++) usleep(50000);
  kill(-group, SIGKILL);
 }
 return NSTerminateNow;
}
@end

@interface DashboardLink : NSObject <NSWindowDelegate, WKUIDelegate, WKNavigationDelegate, WKDownloadDelegate>
@property(retain) NSURL *url;
@property(assign) NSWindow *window;
@property(retain) NSURL *loginFile;
@property(retain) NSDictionary *loginJob;
@end

@implementation DashboardLink
- (void)toggleLogin:(NSMenuItem *)item {
 NSFileManager *fm=[NSFileManager defaultManager];
 NSError *error=nil;
 if (item.state==NSControlStateValueOn) {
  if (![[NSDictionary dictionaryWithContentsOfURL:self.loginFile] isEqual:self.loginJob]) {
   NSAlert *alert=[NSAlert new];
   alert.messageText=@"로그인 항목이 변경되어 그대로 두었습니다.";
   [alert runModal];
   [alert release];
   return;
  }
  if ([fm removeItemAtURL:self.loginFile error:&error]) item.state=NSControlStateValueOff;
 } else {
  NSData *data=[NSPropertyListSerialization dataWithPropertyList:self.loginJob format:NSPropertyListXMLFormat_v1_0 options:0 error:&error];
  if (data && [fm createDirectoryAtURL:self.loginFile.URLByDeletingLastPathComponent withIntermediateDirectories:YES attributes:nil error:&error] &&
      [data writeToURL:self.loginFile options:NSDataWritingWithoutOverwriting error:&error]) item.state=NSControlStateValueOn;
 }
 if (error) [NSApp presentError:error];
}
- (void)browser:(id)sender { [[NSWorkspace sharedWorkspace] openURL:self.url]; }
- (void)show:(id)sender {
 if (!self.window) {
  NSWindowStyleMask style=NSWindowStyleMaskTitled|NSWindowStyleMaskClosable|NSWindowStyleMaskMiniaturizable|NSWindowStyleMaskResizable;
  self.window=[[NSWindow alloc] initWithContentRect:NSMakeRect(0,0,1180,780) styleMask:style backing:NSBackingStoreBuffered defer:NO];
  self.window.delegate=self;
  self.window.title=@"QuectoLLM";
  self.window.contentMinSize=NSMakeSize(540,420);
  self.window.appearance=[NSAppearance appearanceNamed:NSAppearanceNameDarkAqua];
  [self.window center];
  [self.window setFrameAutosaveName:@"QuectoLLM Dashboard"];

  WKWebViewConfiguration *config=[WKWebViewConfiguration new];
  config.websiteDataStore=[WKWebsiteDataStore nonPersistentDataStore];
  WKWebView *view=[[WKWebView alloc] initWithFrame:self.window.contentView.bounds configuration:config];
  [config release];
  view.navigationDelegate=self;
  view.UIDelegate=self;
  self.window.contentView=view;
  [view loadRequest:[NSURLRequest requestWithURL:self.url]];
  [view release];
 }
 [NSApp activateIgnoringOtherApps:YES];
 [self.window makeKeyAndOrderFront:nil];
}
- (void)webViewWebContentProcessDidTerminate:(WKWebView *)view { [view reload]; }
- (void)windowWillClose:(NSNotification *)note {
 self.window=nil;
}
- (void)webView:(WKWebView *)view decidePolicyForNavigationAction:(WKNavigationAction *)action decisionHandler:(void (^)(WKNavigationActionPolicy))decide {
 NSURL *u=action.request.URL;
 if (action.targetFrame.mainFrame && [u.scheme isEqual:self.url.scheme] && [u.host isEqual:self.url.host] &&
     [u.port isEqual:self.url.port] && !u.user && !u.password && (!u.path.length || [u.path isEqual:@"/"])) {
  decide(WKNavigationActionPolicyAllow);
  return;
 }
 if (@available(macOS 11.3, *)) {
  NSString *prefix=[NSString stringWithFormat:@"blob:%@/",self.url.absoluteString];
  if (action.shouldPerformDownload && action.sourceFrame.mainFrame && [u.absoluteString hasPrefix:prefix]) {
   decide(WKNavigationActionPolicyDownload);
   return;
  }
 }
 if (action.navigationType==WKNavigationTypeLinkActivated && [u.scheme isEqual:@"https"] && !u.user && !u.password) {
  [[NSWorkspace sharedWorkspace] openURL:u];
 }
 decide(WKNavigationActionPolicyCancel);
}
- (void)webView:(WKWebView *)view didReceiveAuthenticationChallenge:(NSURLAuthenticationChallenge *)challenge completionHandler:(void (^)(NSURLSessionAuthChallengeDisposition,NSURLCredential *))finish {
 NSURLProtectionSpace *space=challenge.protectionSpace;
 const char *token=getenv("QUECTO_TOKEN");
 if (token && *token && !challenge.previousFailureCount && !space.isProxy &&
     [space.authenticationMethod isEqual:NSURLAuthenticationMethodHTTPBasic] && [space.realm isEqual:@"QuectoLLM"] &&
     [space.protocol isEqual:self.url.scheme] && [space.host isEqual:self.url.host] && space.port==self.url.port.integerValue) {
  finish(NSURLSessionAuthChallengeUseCredential,[NSURLCredential credentialWithUser:@"local" password:[NSString stringWithUTF8String:token] persistence:NSURLCredentialPersistenceForSession]);
 } else {
  finish(NSURLSessionAuthChallengeCancelAuthenticationChallenge,nil);
 }
}
- (void)webView:(WKWebView *)view runJavaScriptConfirmPanelWithMessage:(NSString *)message initiatedByFrame:(WKFrameInfo *)frame completionHandler:(void (^)(BOOL))finish {
 NSAlert *alert=[NSAlert new];
 alert.messageText=message;
 [alert addButtonWithTitle:@"취소"];
 [alert addButtonWithTitle:@"확인"];
 [alert beginSheetModalForWindow:view.window completionHandler:^(NSModalResponse r){ finish(r==NSAlertSecondButtonReturn); }];
 [alert release];
}
- (void)webView:(WKWebView *)view runJavaScriptAlertPanelWithMessage:(NSString *)message initiatedByFrame:(WKFrameInfo *)frame completionHandler:(void (^)(void))finish {
 NSAlert *alert=[NSAlert new];
 alert.messageText=message;
 [alert beginSheetModalForWindow:view.window completionHandler:^(NSModalResponse r){ finish(); }];
 [alert release];
}
- (void)webView:(WKWebView *)view navigationAction:(WKNavigationAction *)action didBecomeDownload:(WKDownload *)download API_AVAILABLE(macos(11.3)) {
 download.delegate=self;
}
- (void)download:(WKDownload *)download decideDestinationUsingResponse:(NSURLResponse *)response suggestedFilename:(NSString *)name completionHandler:(void (^)(NSURL *))finish {
 if (!self.window || ![@[@"csv",@"jsonl"] containsObject:name.pathExtension.lowercaseString]) { finish(nil); return; }
 NSSavePanel *panel=[NSSavePanel savePanel];
 panel.nameFieldStringValue=name.lastPathComponent;
 [panel beginSheetModalForWindow:self.window completionHandler:^(NSModalResponse r){
  finish(r==NSModalResponseOK ? panel.URL : nil);
 }];
}
- (void)download:(WKDownload *)download didFailWithError:(NSError *)error resumeData:(NSData *)data {
 if (error.code!=NSURLErrorCancelled && self.window) [self.window presentError:error];
}
@end

static void runMenu(const char *url, const char *executable, int sidecarGroup){
 @autoreleasepool {
 NSApplication *app=[NSApplication sharedApplication];
 QuectoAppDelegate *delegate=[[QuectoAppDelegate alloc] init];
 delegate.sidecarGroup=sidecarGroup;
 app.delegate=delegate;
 [app setActivationPolicy:NSApplicationActivationPolicyAccessory];
 NSStatusItem *item=[[NSStatusBar systemStatusBar] statusItemWithLength:NSVariableStatusItemLength];
 NSString *mark=@"<svg xmlns='http://www.w3.org/2000/svg' width='18' height='18' viewBox='0 0 64 64'>"
                 "<g fill='none' stroke='black' stroke-width='7' stroke-linecap='round'>"
                 "<circle cx='28' cy='30' r='14'/><path d='M42 23v20q0 9 8 9'/></g>"
                 "<circle cx='42' cy='10' r='5'/></svg>";
 NSImage *icon=[[NSImage alloc] initWithData:[mark dataUsingEncoding:NSUTF8StringEncoding]];
 if (icon.valid) {
   icon.template=YES;
   item.button.image=icon;
 } else {
   item.button.title=@"Quecto";
 }
 item.button.toolTip=@"QuectoLLM";
 [item.button setAccessibilityLabel:@"QuectoLLM"];
 NSMenu *menu=[NSMenu new];
 NSMenuItem *link=[menu addItemWithTitle:@"대시보드 열기" action:@selector(show:) keyEquivalent:@""];
 DashboardLink *target=[DashboardLink new];
 target.url=[NSURL URLWithString:[NSString stringWithUTF8String:url]];
 link.target=target;
 [menu addItemWithTitle:@"브라우저에서 열기" action:@selector(browser:) keyEquivalent:@""].target=target;
 [menu addItem:[NSMenuItem separatorItem]];
 NSString *label=@"me.justn.quectollm.tray";
 NSString *path=[@"~/Library/LaunchAgents/me.justn.quectollm.tray.plist" stringByExpandingTildeInPath];
 target.loginFile=[NSURL fileURLWithPath:path];
 NSString *binary=[NSString stringWithUTF8String:executable];
 target.loginJob=@{@"Label":label, @"ProgramArguments":@[binary,@"-tray"], @"RunAtLoad":@YES};
 BOOL exists=[[NSFileManager defaultManager] fileExistsAtPath:path];
 BOOL registered=exists && [[NSDictionary dictionaryWithContentsOfURL:target.loginFile] isEqual:target.loginJob];
 BOOL available=registered || (!exists && binary.length);
 NSMenuItem *login=[menu addItemWithTitle:@"로그인 시 자동 실행" action:available ? @selector(toggleLogin:) : NULL keyEquivalent:@""];
 login.target=target;
 login.state=registered ? NSControlStateValueOn : NSControlStateValueOff;
 if (!available) login.toolTip=exists ? @"다른 로그인 항목이 이미 있습니다." : @"기본 설정과 키체인을 사용할 때 지원합니다.";
 [menu addItem:[NSMenuItem separatorItem]];
 NSMenu *edit=[NSMenu new];
 [edit addItemWithTitle:@"실행 취소" action:@selector(undo:) keyEquivalent:@"z"];
 [edit addItemWithTitle:@"오려두기" action:@selector(cut:) keyEquivalent:@"x"];
 [edit addItemWithTitle:@"복사" action:@selector(copy:) keyEquivalent:@"c"];
 [edit addItemWithTitle:@"붙여넣기" action:@selector(paste:) keyEquivalent:@"v"];
 [edit addItemWithTitle:@"전체 선택" action:@selector(selectAll:) keyEquivalent:@"a"];
 [edit addItemWithTitle:@"창 닫기" action:@selector(performClose:) keyEquivalent:@"w"];
 app.mainMenu=[[[NSMenu alloc] initWithTitle:@"QuectoLLM"] autorelease];
 NSMenu *application=[[[NSMenu alloc] initWithTitle:@"QuectoLLM"] autorelease];
 [application addItemWithTitle:@"QuectoLLM 종료" action:@selector(terminate:) keyEquivalent:@"q"].target=app;
 [app.mainMenu addItemWithTitle:@"QuectoLLM" action:NULL keyEquivalent:@""].submenu=application;
 [app.mainMenu addItemWithTitle:@"편집" action:NULL keyEquivalent:@""].submenu=edit;
 [edit release];
 NSMenuItem *quit=[menu addItemWithTitle:@"종료" action:@selector(terminate:) keyEquivalent:@"q"];
 quit.target=app;
 item.menu=menu;
 [app run];
 }
}
*/
import "C"
import (
	"flag"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unsafe"
)

func init() { runtime.LockOSThread() }

// launchd does not inherit shell configuration. Only offer the default
// tray invocation so a login cannot silently drop auth or routing flags.
func loginExecutable() string {
	path, err := os.Executable()
	if err != nil || !filepath.IsAbs(path) || strings.HasPrefix(path, os.TempDir()+"/") {
		return ""
	}
	flag.Visit(func(f *flag.Flag) {
		if f.Name != "tray" {
			path = ""
		}
	})
	for _, env := range os.Environ() {
		if strings.HasPrefix(env, "QUECTO_") {
			return ""
		}
	}
	for _, spec := range sources {
		if os.Getenv(spec.env) != "" || os.Getenv(spec.alias) != "" {
			return ""
		}
	}
	return path
}

func menu(url string) {
	address, executable := C.CString(url), C.CString(loginExecutable())
	defer C.free(unsafe.Pointer(address))
	defer C.free(unsafe.Pointer(executable))
	C.runMenu(address, executable, C.int(workbuddySidecarGroup.Load()))
}
