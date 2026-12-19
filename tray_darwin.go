//go:build darwin && cgo

package main

/*
#cgo CFLAGS: -x objective-c
#cgo LDFLAGS: -framework Cocoa
#import <Cocoa/Cocoa.h>
@interface DashboardLink : NSObject
@property(retain) NSURL *url;
-(void)show:(id)sender;
@end
@implementation DashboardLink
-(void)show:(id)sender { [[NSWorkspace sharedWorkspace] openURL:self.url]; }
@end
static void runMenu(const char *url){
 @autoreleasepool {
 NSApplication *app=[NSApplication sharedApplication];
 [app setActivationPolicy:NSApplicationActivationPolicyAccessory];
 NSStatusItem *item=[[NSStatusBar systemStatusBar] statusItemWithLength:NSVariableStatusItemLength];
 item.button.title=@"Quecto";
 NSMenu *menu=[NSMenu new];
 NSMenuItem *link=[menu addItemWithTitle:@"대시보드 열기" action:@selector(show:) keyEquivalent:@""];
 DashboardLink *target=[DashboardLink new];
 target.url=[NSURL URLWithString:[NSString stringWithUTF8String:url]];
 link.target=target;
 NSMenuItem *quit=[menu addItemWithTitle:@"종료" action:@selector(terminate:) keyEquivalent:@"q"];
 quit.target=app;
 item.menu=menu;
 [app run];
 }
}
*/
import "C"
import "runtime"

func init()           { runtime.LockOSThread() }
func menu(url string) { C.runMenu(C.CString(url)) }
