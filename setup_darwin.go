//go:build darwin && cgo

package main

/*
#cgo CFLAGS: -x objective-c -fblocks
#cgo LDFLAGS: -framework Cocoa -framework Security
#import <Cocoa/Cocoa.h>
#import <Security/Security.h>

static NSMutableDictionary *queryFor(const char *provider) {
 return [@{(id)kSecClass:(id)kSecClassGenericPassword,
           (id)kSecAttrService:@"QuectoLLM.providers",
           (id)kSecAttrAccount:[NSString stringWithUTF8String:provider]} mutableCopy];
}
static char *providerKey(const char *provider, int interactive, int *blocked) {
 @autoreleasepool {
  NSMutableDictionary *q=queryFor(provider);
  q[(id)kSecReturnData]=@YES;
  CFTypeRef data=NULL;
  // The login keychain uses the legacy macOS backend. Suppress UI only during single-threaded startup.
#pragma clang diagnostic push
#pragma clang diagnostic ignored "-Wdeprecated-declarations"
  Boolean previous=false;
  OSStatus status=errSecSuccess;
  if(!interactive) {
   status=SecKeychainGetUserInteractionAllowed(&previous);
   if(status==errSecSuccess) status=SecKeychainSetUserInteractionAllowed(false);
  }
  if(status==errSecSuccess) {
   status=SecItemCopyMatching((CFDictionaryRef)q,&data);
   if(!interactive) SecKeychainSetUserInteractionAllowed(previous);
  }
#pragma clang diagnostic pop
  *blocked=status!=errSecSuccess && status!=errSecItemNotFound;
  [q release];
  if(status!=errSecSuccess) return NULL;
  NSString *value=[[NSString alloc] initWithData:(NSData *)data encoding:NSUTF8StringEncoding];
  CFRelease(data);
  char *key=value ? strdup(value.UTF8String) : NULL;
  [value release];
  return key;
 }
}
static int addKey(const char *provider,const char *key) {
 @autoreleasepool {
  NSMutableDictionary *q=queryFor(provider);
  q[(id)kSecValueData]=[NSData dataWithBytes:key length:strlen(key)];
  OSStatus status=SecItemAdd((CFDictionaryRef)q,NULL);
  [q release];
  return status==errSecSuccess;
 }
}
static int saveAlert(const char *account, const char *url) {
 @autoreleasepool {
  NSMutableDictionary *q=queryFor(account);
  OSStatus status;
  if (url[0]) {
   NSData *data=[NSData dataWithBytes:url length:strlen(url)];
   status=SecItemUpdate((CFDictionaryRef)q,(CFDictionaryRef)@{(id)kSecValueData:data});
   if(status==errSecItemNotFound) {
    q[(id)kSecValueData]=data;
    status=SecItemAdd((CFDictionaryRef)q,NULL);
   }
  } else {
   status=SecItemDelete((CFDictionaryRef)q);
   if(status==errSecItemNotFound) status=errSecSuccess;
  }
  [q release];
  return status==errSecSuccess;
 }
}
static char *confirmedClipboard(const char *provider, long *version) {
 __block char *key=NULL;
 dispatch_sync(dispatch_get_main_queue(), ^{
  NSPasteboard *board=[NSPasteboard generalPasteboard];
  NSInteger before=board.changeCount;
  NSAlert *alert=[NSAlert new];
  alert.messageText=[NSString stringWithFormat:@"%s 키를 가져올까요?",provider];
  alert.informativeText=@"클립보드에 이 공급자의 API 키만 있는지 확인하세요. 공식 서버로 전송해 검증한 뒤 이 Mac의 키체인에 저장합니다.";
  [alert addButtonWithTitle:@"취소"];
  [alert addButtonWithTitle:@"검증 후 저장"];
  [NSApp activateIgnoringOtherApps:YES];
  if([alert runModal]==NSAlertSecondButtonReturn && before==board.changeCount) {
   NSString *text=[board stringForType:NSPasteboardTypeString];
   if(text && text.length<=4096 && before==board.changeCount) {
    key=strdup(text.UTF8String);
    *version=before;
   }
  }
  [alert release];
 });
 return key;
}
static void clearImported(long version) {
 dispatch_sync(dispatch_get_main_queue(), ^{
  NSPasteboard *board=[NSPasteboard generalPasteboard];
  if(board.changeCount==version) [board clearContents];
 });
}
*/
import "C"
import "unsafe"

func localSetup(c *catalogStore) *setupService {
	if c.policy != nil {
		hook := &c.policy.webhook
		const id = "alert-webhook-v1"
		hook.url, hook.locked = readProviderKey(id, false)
		hook.save = func(url string) bool {
			account, value := C.CString(id), C.CString(url)
			defer C.free(unsafe.Pointer(account))
			defer C.free(unsafe.Pointer(value))
			return C.saveAlert(account, value) != 0
		}
	}

	s := &setupService{current: c, reload: func() { c.refresh(c.Load().freeOnly) }, clipboard: confirmedKey, save: saveProviderKey, verify: verifyProvider, readKey: readProviderKey}
	s.loadSaved()
	return s
}

func readProviderKey(provider string, interactive bool) (string, bool) {
	id := C.CString(provider)
	defer C.free(unsafe.Pointer(id))
	var ask, blocked C.int
	if interactive {
		ask = 1
	}
	key := C.providerKey(id, ask, &blocked)
	if key == nil {
		return "", blocked != 0
	}
	defer C.free(unsafe.Pointer(key))
	return C.GoString(key), false
}

func confirmedKey(spec source) (string, func()) {
	name := C.CString(spec.name)
	defer C.free(unsafe.Pointer(name))
	var version C.long
	value := C.confirmedClipboard(name, &version)
	if value == nil {
		return "", nil
	}
	defer C.free(unsafe.Pointer(value))
	return C.GoString(value), func() { C.clearImported(version) }
}
func saveProviderKey(id, key string) bool {
	account, value := C.CString(id), C.CString(key)
	defer C.free(unsafe.Pointer(account))
	defer C.free(unsafe.Pointer(value))
	return C.addKey(account, value) != 0
}
