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
