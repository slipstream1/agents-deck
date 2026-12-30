// agents deck on the Guition ESP32-S3-4848S040 (the 4" "86 box"): the
// deck as a 4 x 4 grid of tiles on the 480 x 480 screen, with touch.
//
// This file is the board: the ST7701 panel on RGB parallel, the GT911 touch
// and the backlight. Everything else is panel-core's grid_app.h. The panel
// scan is waveshare-touch-lcd-4's, without its 180 degree turn.
//
// The BOOT button is on GPIO0, which is also the panel's R4: it can't be read
// while the screen runs, so this board is touch only.
#include <Arduino.h>
#include <Arduino_GFX_Library.h>
#include <Wire.h>
#include <esp_lcd_panel_ops.h>
#include <esp_lcd_panel_rgb.h>

#include "grid_app.h"
#include "layout_big.h"

#define FW_VERSION "0.1.0"

constexpr int kW = 480, kH = 480;
constexpr int kBouncePx = kW * 10;             // whole lines that divide the frame
constexpr int PIN_SDA = 19, PIN_SCL = 45, PIN_BACKLIGHT = 38;
constexpr uint8_t ADDR_GT911 = 0x5D, ADDR_GT911_ALT = 0x14;

static Arduino_DataBus* spiBus = new Arduino_SWSPI(GFX_NOT_DEFINED, 39 /* CS */, 48 /* SCK */, 47 /* MOSI */, GFX_NOT_DEFINED);
static uint8_t gt911 = 0;

// ---------------------------------------------------------------- display
// Three frames in PSRAM: the panel scans one while the next is drawn into
// another. The LCD interrupt refills two bounce buffers in internal RAM from
// the frame on screen, and a new frame goes on screen at the start of a panel
// frame. Strips are copied in by rows, skipping rows that didn't change.
namespace scan {
constexpr int kSlots = 3;
static uint16_t* frames[kSlots];                       // PSRAM
static const uint16_t* rows[kSlots][kH];               // what each slot shows, row by row (internal RAM)
static uint32_t hashes[kSlots][kH];                    // each frame's rows as last copied in
static bool hashed[kSlots];                            // false: the frame was drawn whole, its hashes are stale
static FrameSplit splits[kSlots];                      // a slot showing two pictures side by side (home's pages sliding)
static bool isSplit[kSlots];
static volatile int onScreen = -1, next = -1;          // the slots the interrupt shows and shows next
static int drawing = -1;                               // the slot being drawn into
static portMUX_TYPE lock = portMUX_INITIALIZER_UNLOCKED;
static esp_lcd_panel_handle_t panel = nullptr;

// A slot neither on screen nor waiting to be (there always is one of three).
static int freeSlot() {
  portENTER_CRITICAL(&lock);
  const int a = next, b = onScreen;
  portEXIT_CRITICAL(&lock);
  for (int k = 0; k < kSlots; k++)
    if (k != a && k != b) return k;
  return 0;
}

static void show(int k) {
  portENTER_CRITICAL(&lock);
  next = k;
  portEXIT_CRITICAL(&lock);
  drawing = -1;
}

static void slotRows(int k) {
  isSplit[k] = false;
  for (int y = 0; y < kH; y++) rows[k][y] = frames[k] + (size_t)y * kW;
}

// The interrupt: `len` bytes of the panel from pixel `pos` (whole lines), from
// the frame on screen.
static IRAM_ATTR bool fill(esp_lcd_panel_handle_t, void* buf, int pos, int len, void*) {
  if (pos == 0) {                                      // a new panel frame: the next picture, if there is one
    portENTER_CRITICAL_ISR(&lock);
    if (next >= 0) {
      onScreen = next;
      next = -1;
    }
    portEXIT_CRITICAL_ISR(&lock);
  }
  uint32_t* out = (uint32_t*)buf;
  const int k = onScreen, y0 = pos / kW, n = len / 2 / kW;
  if (k < 0) {
    for (int i = 0; i < len / 4; i++) out[i] = 0;
    return false;
  }
  if (isSplit[k]) {                                    // two pictures: pixel x < W - s from a at x + s, else b
    const FrameSplit& sp = splits[k];
    uint16_t* o = (uint16_t*)buf;
    const int na = kW - sp.shift;
    for (int y = y0; y < y0 + n; y++) {
      const size_t row = (size_t)y * kW;
      if (sp.a) for (const uint16_t* p = sp.a + row + sp.shift; p < sp.a + row + kW; p++) *o++ = *p;
      else for (int i = 0; i < na; i++) *o++ = sp.fill;
      if (sp.b) for (const uint16_t* p = sp.b + row; p < sp.b + row + sp.shift; p++) *o++ = *p;
      else for (int i = 0; i < sp.shift; i++) *o++ = sp.fill;
    }
    return false;
  }
  for (int y = y0; y < y0 + n; y++) {
    const uint32_t* in = (const uint32_t*)rows[k][y];
    for (int i = 0; i < kW / 2; i += 4, in += 4, out += 4) {
      out[0] = in[0];
      out[1] = in[1];
      out[2] = in[2];
      out[3] = in[3];
    }
  }
  return false;
}

static uint32_t rowHash(const uint16_t* px) {
  const uint32_t* w = (const uint32_t*)px;
  uint32_t h = 2166136261u;
  for (int i = 0; i < kW / 2; i++) h = (h ^ w[i]) * 16777619u;
  return h;
}

// grid_app.h: a strip of the next frame, from internal RAM.
static void pushStrip(const uint16_t* px, int y0, int n, bool last) {
  if (y0 == 0 || drawing < 0) {
    drawing = freeSlot();
    slotRows(drawing);                                 // (a slide may have pointed its rows elsewhere)
    if (!hashed[drawing]) {
      for (int y = 0; y < kH; y++) hashes[drawing][y] = 0;
      hashed[drawing] = true;
    }
  }
  const int k = drawing;
  for (int y = y0; y < y0 + n; y++, px += kW) {
    const uint32_t h = rowHash(px) | 1;                // never 0: 0 is "not copied yet"
    if (hashes[k][y] == h) continue;
    hashes[k][y] = h;
    memcpy(frames[k] + (size_t)y * kW, px, kW * 2);
  }
  if (last) show(k);
}

// A whole frame: drawn into a free slot, which then needs every row next time it is drawn in strips.
static uint16_t* frameBegin() {
  if (!panel) return nullptr;
  drawing = freeSlot();
  slotRows(drawing);
  hashed[drawing] = false;
  return frames[drawing];
}

static void push(const uint16_t* frame) {
  if (drawing >= 0 && frame == frames[drawing]) show(drawing);
}

// Rows a layout keeps (the board's panel sliding): shown as they are.
static void pushRows(const uint16_t* const* r) {
  const int k = drawing >= 0 ? drawing : freeSlot();
  for (int y = 0; y < kH; y++) rows[k][y] = r[y];
  isSplit[k] = false;
  hashed[k] = false;
  show(k);
}

// Two pictures side by side (home's pages sliding): composed as the interrupt refills.
static void pushSplit(const FrameSplit& sp) {
  const int k = drawing >= 0 ? drawing : freeSlot();
  splits[k] = sp;
  isSplit[k] = true;
  hashed[k] = false;
  show(k);
}

// The panel at 12 MHz, with no frame buffer and fill() as the bounce buffers'
// source. Pins and timings: Arduino_GFX's ESP32_4848S040_86BOX_GUITION.
static bool begin() {
  for (int k = 0; k < kSlots; k++) {
    frames[k] = (uint16_t*)heap_caps_calloc((size_t)kW * kH, 2, MALLOC_CAP_SPIRAM);
    if (!frames[k]) return false;
    slotRows(k);
  }
  esp_lcd_rgb_panel_config_t cfg = {};
  cfg.clk_src = LCD_CLK_SRC_DEFAULT;
  cfg.timings.pclk_hz = 12000000;
  cfg.timings.h_res = kW;
  cfg.timings.v_res = kH;
  cfg.timings.hsync_front_porch = 10;
  cfg.timings.hsync_pulse_width = 8;
  cfg.timings.hsync_back_porch = 50;
  cfg.timings.vsync_front_porch = 10;
  cfg.timings.vsync_pulse_width = 8;
  cfg.timings.vsync_back_porch = 20;
  cfg.timings.flags.hsync_idle_low = 0;              // polarity 1
  cfg.timings.flags.vsync_idle_low = 0;
  cfg.timings.flags.de_idle_high = 0;
  cfg.timings.flags.pclk_active_neg = 0;             // pclk on the rising edge
  cfg.timings.flags.pclk_idle_high = 0;
  cfg.data_width = 16;
  cfg.bits_per_pixel = 16;
  cfg.num_fbs = 0;
  cfg.bounce_buffer_size_px = kBouncePx;
  cfg.dma_burst_size = 64;
  cfg.hsync_gpio_num = 16;
  cfg.vsync_gpio_num = 17;
  cfg.de_gpio_num = 18;
  cfg.pclk_gpio_num = 21;
  cfg.disp_gpio_num = -1;
  const int data[16] = {4, 5, 6, 7, 15,                // B0..B4
                        8, 20, 3, 46, 9, 10,           // G0..G5
                        11, 12, 13, 14, 0};            // R0..R4
  for (int i = 0; i < 16; i++) cfg.data_gpio_nums[i] = data[i];
  cfg.flags.disp_active_low = 1;
  cfg.flags.no_fb = 1;
  if (esp_lcd_new_rgb_panel(&cfg, &panel) != ESP_OK) return false;
  esp_lcd_rgb_panel_event_callbacks_t cbs = {};
  cbs.on_bounce_empty = fill;
  if (esp_lcd_rgb_panel_register_event_callbacks(panel, &cbs, nullptr) != ESP_OK) return false;
  if (esp_lcd_panel_reset(panel) != ESP_OK || esp_lcd_panel_init(panel) != ESP_OK) return false;
  return true;
}
}  // namespace scan

// ---------------------------------------------------------------- I2C
static bool i2cWrite(uint8_t addr, const uint8_t* data, size_t n) {
  Wire.beginTransmission(addr);
  Wire.write(data, n);
  return Wire.endTransmission() == 0;
}

static bool i2cPresent(uint8_t addr) {
  Wire.beginTransmission(addr);
  return Wire.endTransmission() == 0;
}

// A stuck slave can hold SDA low after a reset: clock it free (as the BSP does).
static void i2cRecover() {
  pinMode(PIN_SDA, INPUT_PULLUP);
  pinMode(PIN_SCL, OUTPUT);
  for (int i = 0; i < 9; i++) {
    digitalWrite(PIN_SCL, LOW);
    delayMicroseconds(5);
    digitalWrite(PIN_SCL, HIGH);
    delayMicroseconds(5);
  }
  pinMode(PIN_SCL, INPUT_PULLUP);
}

// ---------------------------------------------------------------- GT911
static bool gtRead(uint16_t reg, uint8_t* out, size_t n) {
  Wire.beginTransmission(gt911);
  Wire.write((uint8_t)(reg >> 8));
  Wire.write((uint8_t)reg);
  if (Wire.endTransmission(false) != 0) return false;
  if (Wire.requestFrom(gt911, (uint8_t)n) != n) return false;
  for (size_t i = 0; i < n; i++) out[i] = Wire.read();
  return true;
}

static void gtWrite8(uint16_t reg, uint8_t v) {
  const uint8_t d[3] = {(uint8_t)(reg >> 8), (uint8_t)reg, v};
  i2cWrite(gt911, d, 3);
}

// The GT911 answers only some time after power-on, later than boardBegin(): look until it does.
static bool findTouch() {
  static uint32_t lastLook = 0;
  if (millis() - lastLook < 250) return false;
  lastLook = millis();
  gt911 = i2cPresent(ADDR_GT911) ? ADDR_GT911 : i2cPresent(ADDR_GT911_ALT) ? ADDR_GT911_ALT : 0;
  if (gt911) PANEL_LOG("4848s040: gt911 0x%02X at %u ms", gt911, (unsigned)millis());
  return gt911 != 0;
}

static bool touch(int& x, int& y) {
  static bool lastDown = false;
  static int lastX = 0, lastY = 0;
  static uint32_t lastPoll = 0;
  if (!gt911 && !findTouch()) return false;
  if (millis() - lastPoll < 15) { x = lastX; y = lastY; return lastDown; }   // ~60 Hz is plenty
  lastPoll = millis();
  uint8_t status = 0;
  if (!gtRead(0x814E, &status, 1)) return lastDown = false;
  if (!(status & 0x80)) { x = lastX; y = lastY; return lastDown; }        // no new report: same as before
  const int n = status & 0x0F;
  if (n > 0) {
    uint8_t p[6];
    if (gtRead(0x8150, p, sizeof p)) {
      lastX = p[0] | p[1] << 8;
      lastY = p[2] | p[3] << 8;
    }
  }
  gtWrite8(0x814E, 0);
  lastDown = n > 0;
  x = lastX;
  y = lastY;
  return lastDown;
}

// ---------------------------------------------------------------- the board
static bool boardBegin() {
  if (!spiBus->begin()) return false;
  spiBus->sendCommand(0x01);                         // software reset
  delay(120);
  spiBus->batchOperation(st7701_type9_init_operations, sizeof(st7701_type9_init_operations));
  if (!scan::begin()) return false;
  i2cRecover();
  Wire.begin(PIN_SDA, PIN_SCL, 400000);
  return true;
}

static void brightness(uint8_t level) { analogWrite(PIN_BACKLIGHT, level); }

void setup() {
  GridBoard b{};
  b.type = "guition-4848s040";
  static const BigPanel layout(specBig480());   // the desk panel's UI at 2/3
  b.layout = &layout;
  b.begin = boardBegin;
  b.push = scan::push;
  b.pushRows = scan::pushRows;
  b.frameBegin = scan::frameBegin;
  b.stripRows = 24;                                   // 23 KB of internal RAM
  b.pushStrip = scan::pushStrip;
  b.pushSplit = scan::pushSplit;
  b.touch = touch;
  b.brightness = brightness;
  b.bootPin = -1;
  b.brightActive = 255;
  b.brightIdle = 60;
  gridAppSetup(b, FW_VERSION);
  Serial.setRxFIFOFull(64);                           // the UART's FIFO is 128 bytes: leave the LCD interrupt time to finish
}

void loop() { gridAppLoop(); }
