// RemoteInk overlay: a click-through transparent window covering every screen
// that draws mirrored annotation strokes. Driven from Go via the ri_overlay_*
// C API below; all AppKit work happens on the main thread.
#import <Cocoa/Cocoa.h>
#include <stdlib.h>
#include <string.h>

@interface RInkStroke : NSObject
@property (nonatomic, copy) NSString *tool;
@property (nonatomic, copy) NSString *color;
@property (nonatomic, assign) double size;
@property (nonatomic, copy) NSArray<NSValue *> *points; // boxed NSPoint (flipped, top-left)
@property (nonatomic, copy) NSString *text;
@end
@implementation RInkStroke
@end

static NSMutableArray<RInkStroke *> *gStrokes = nil;
static NSWindow *gWindow = nil;

static NSColor *RInkColorNamed(NSString *name, double alpha) {
  NSString *c = [[name ?: @"" stringByTrimmingCharactersInSet:[NSCharacterSet whitespaceAndNewlineCharacterSet]] lowercaseString];
  if (c.length == 0) return [NSColor colorWithCalibratedRed:1 green:0 blue:0 alpha:alpha];
  if ([c hasPrefix:@"#"]) {
    NSString *hex = [c substringFromIndex:1];
    unsigned int v = 0;
    if (hex.length >= 6) {
      NSScanner *sc = [NSScanner scannerWithString:[hex substringToIndex:6]];
      [sc scanHexInt:&v];
      return [NSColor colorWithCalibratedRed:((v >> 16) & 0xff) / 255.0
                                       green:((v >> 8) & 0xff) / 255.0
                                        blue:(v & 0xff) / 255.0
                                       alpha:alpha];
    }
    return [NSColor colorWithCalibratedRed:1 green:0 blue:0 alpha:alpha];
  }
  if ([c isEqualToString:@"red"]) return [NSColor colorWithCalibratedRed:1 green:0.1 blue:0.1 alpha:alpha];
  if ([c isEqualToString:@"green"]) return [NSColor colorWithCalibratedRed:0.1 green:0.8 blue:0.2 alpha:alpha];
  if ([c isEqualToString:@"blue"]) return [NSColor colorWithCalibratedRed:0.1 green:0.3 blue:1 alpha:alpha];
  if ([c isEqualToString:@"yellow"]) return [NSColor colorWithCalibratedRed:1 green:0.9 blue:0.1 alpha:alpha];
  if ([c isEqualToString:@"orange"]) return [NSColor colorWithCalibratedRed:1 green:0.55 blue:0.05 alpha:alpha];
  if ([c isEqualToString:@"purple"]) return [NSColor colorWithCalibratedRed:0.6 green:0.2 blue:0.9 alpha:alpha];
  if ([c isEqualToString:@"cyan"]) return [NSColor colorWithCalibratedRed:0.1 green:0.85 blue:0.9 alpha:alpha];
  if ([c isEqualToString:@"pink"]) return [NSColor colorWithCalibratedRed:1 green:0.4 blue:0.7 alpha:alpha];
  if ([c isEqualToString:@"white"]) return [NSColor colorWithCalibratedRed:1 green:1 blue:1 alpha:alpha];
  if ([c isEqualToString:@"black"]) return [NSColor colorWithCalibratedRed:0 green:0 blue:0 alpha:alpha];
  return [NSColor colorWithCalibratedRed:1 green:0 blue:0 alpha:alpha];
}

@interface RInkView : NSView
@end

@implementation RInkView

- (BOOL)isFlipped { return YES; }
- (BOOL)acceptsFirstResponder { return NO; }
- (BOOL)opaque { return NO; }

- (void)drawRect:(NSRect)dirty {
  [[NSColor clearColor] set];
  NSRectFillUsingOperation(self.bounds, NSCompositingOperationCopy);
  if (gStrokes == nil) return;
  double sx = self.bounds.size.width / 1024.0;
  double sy = self.bounds.size.height / 660.0;
  if (sx <= 0) sx = 1;
  if (sy <= 0) sy = 1;
  for (RInkStroke *s in gStrokes) {
    NSArray<NSValue *> *pts = s.points;
    if (pts.count == 0) continue;
    BOOL eraser = [s.tool isEqualToString:@"eraser"];
    if ([s.tool isEqualToString:@"text1"]) {
      NSPoint p0 = pts.firstObject.pointValue;
      double sz = (s.size > 0 ? s.size : 28.0) * sy;
      NSDictionary *attrs = @{
        NSFontAttributeName : [NSFont boldSystemFontOfSize:sz],
        NSForegroundColorAttributeName : eraser ? [NSColor clearColor] : RInkColorNamed(s.color, 0.98),
      };
      [s.text ?: @"" drawAtPoint:NSMakePoint(p0.x * sx, p0.y * sy) withAttributes:attrs];
      continue;
    }
    CGFloat width = (s.size > 0 ? s.size : 6.0) * sx;
    NSBezierPath *path = [NSBezierPath bezierPath];
    path.lineWidth = width;
    path.lineCapStyle = NSLineCapStyleRound;
    path.lineJoinStyle = NSLineJoinStyleRound;
    NSPoint p0 = pts.firstObject.pointValue;
    [path moveToPoint:NSMakePoint(p0.x * sx, p0.y * sy)];
    for (NSUInteger i = 1; i < pts.count; i++) {
      NSPoint p = pts[i].pointValue;
      [path lineToPoint:NSMakePoint(p.x * sx, p.y * sy)];
    }
    if (pts.count == 1) {
      [path appendBezierPathWithOvalInRect:NSMakeRect(p0.x * sx - width / 2, p0.y * sy - width / 2, width, width)];
      [path fill];
      continue;
    }
    NSColor *strokeColor = eraser ? [NSColor clearColor] : RInkColorNamed(s.color, 0.95);
    [strokeColor setStroke];
    [path stroke];
  }
}

@end

static void RInkApplyAdd(RInkStroke *stroke) {
  if (gStrokes == nil) gStrokes = [NSMutableArray array];
  [gStrokes addObject:stroke];
  [gWindow.contentView setNeedsDisplay:YES];
}

static void RInkApplyClear(void) {
  [gStrokes removeAllObjects];
  [gWindow.contentView setNeedsDisplay:YES];
}

void ri_overlay_run(void) {
  @autoreleasepool {
    [NSApplication sharedApplication];
    [NSApp setActivationPolicy:NSApplicationActivationPolicyAccessory];
    NSRect unionRect = NSZeroRect;
    for (NSScreen *scr in [NSScreen screens]) {
      unionRect = NSUnionRect(unionRect, scr.frame);
    }
    if (NSIsEmptyRect(unionRect)) unionRect = NSMakeRect(0, 0, 1280, 800);
    gWindow = [[NSWindow alloc] initWithContentRect:unionRect
                                          styleMask:NSWindowStyleMaskBorderless
                                            backing:NSBackingStoreBuffered
                                              defer:NO];
    gWindow.opaque = NO;
    gWindow.backgroundColor = [NSColor clearColor];
    gWindow.hasShadow = NO;
    gWindow.ignoresMouseEvents = YES;
    gWindow.level = NSScreenSaverWindowLevel;
    gWindow.collectionBehavior = NSWindowCollectionBehaviorCanJoinAllSpaces |
                                 NSWindowCollectionBehaviorStationary |
                                 NSWindowCollectionBehaviorFullScreenAuxiliary;
    RInkView *view = [[RInkView alloc] initWithFrame:NSMakeRect(0, 0, unionRect.size.width, unionRect.size.height)];
    gWindow.contentView = view;
    gStrokes = [NSMutableArray array];
    [gWindow orderFrontRegardless];
    [NSApp run];
  }
}

void ri_overlay_add(const char *tool, const char *color, double size,
                    const char *pointsCsv, const char *text) {
  NSString *toolS = tool ? [NSString stringWithUTF8String:tool] : @"";
  NSString *colorS = color ? [NSString stringWithUTF8String:color] : @"";
  NSString *pointsS = pointsCsv ? [NSString stringWithUTF8String:pointsCsv] : @"";
  NSString *textS = text ? [NSString stringWithUTF8String:text] : @"";
  dispatch_async(dispatch_get_main_queue(), ^{
    RInkStroke *s = [[RInkStroke alloc] init];
    s.tool = toolS;
    s.color = colorS;
    s.size = size;
    s.text = textS;
    NSMutableArray<NSValue *> *pts = [NSMutableArray array];
    for (NSString *pair in [pointsS componentsSeparatedByString:@";"]) {
      NSArray<NSString *> *xy = [pair componentsSeparatedByString:@","];
      if (xy.count != 2) continue;
      [pts addObject:[NSValue valueWithPoint:NSMakePoint([xy[0] doubleValue], [xy[1] doubleValue])]];
    }
    s.points = pts;
    RInkApplyAdd(s);
  });
}

void ri_overlay_clear(void) {
  dispatch_async(dispatch_get_main_queue(), ^{
    RInkApplyClear();
  });
}
