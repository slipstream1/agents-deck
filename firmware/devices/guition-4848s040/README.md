# guition-4848s040: the deck on the Guition 4″ "86 box" panel

The deck's 4×4 board on a Guition ESP32-S3-4848S040 (480×480 ST7701 LCD, GT911 touch, 16 MB flash,
octal PSRAM), over USB or Wi-Fi with [Deck Link](../../../docs/link/protocol.md). The screens are those
of the [Waveshare 4″](../waveshare-touch-lcd-4/README.md), which it shares its layout with
(`layout_big.h`, `specBig480()`).

## What differs from the Waveshare 4″

- **USB** goes through a CH340 (`1a86:7523`) on UART0, at 115200 baud. The chip's own USB can't be
  used: GPIO19 is the touch's SDA and GPIO20 the panel's G1.
- **No BOOT button while it runs.** GPIO0 is also the panel's R4, so what the other boards do with
  BOOT isn't there: swipe right to go back, and swipe or tap the page bars to change page.
- **The picture isn't turned**, and the backlight is plain PWM on GPIO38.

It needs scope `act` to answer, focus and interrupt; stop, resume and remove need `admin`.

## Build and flash

From the root of the clone:

```sh
AGENTS_DECK_VERSION=0.8.0-dev.1 pio run -d firmware/devices/guition-4848s040/idf5 -e idf5
python .github/scripts/firmware_release.py build --board guition-4848s040 \
  --name "Guition ESP32-S3-4848S040" --dir firmware/devices/guition-4848s040/idf5 --env idf5 \
  --version 0.8.0-dev.1 --out dist
agentctl flash COM5 dist/agents-deck-guition-4848s040-0.8.0-dev.1.bin --baud 115200
agentctl link add COM5
```

`--baud 115200` is needed: on the board this was tried on, the bootloader didn't answer at `agentctl`'s
default 460800. **Install** in Settings uses that default, so it may fail the same way (not tried).

The env `idf5-debug` adds one-line notes on the USB port (link, frame time, memory). The first build
rebuilds the Arduino libraries; see [flashing.md](../../../docs/flashing.md) if SCons fails.

## Hardware

Pins and timings are Arduino_GFX's `ESP32_4848S040_86BOX_GUITION`; the touch pins are from
[platformio-espressif32-sunton](https://github.com/rzeldent/platformio-espressif32-sunton):

| part | pins |
|---|---|
| ST7701 RGB | DE 18, VSYNC 17, HSYNC 16, PCLK 21; R 11 12 13 14 0; G 8 20 3 46 9 10; B 4 5 6 7 15 |
| ST7701 init (3-wire SPI) | CS 39, SCK 48, SDA 47; Arduino_GFX `st7701_type9_init_operations` |
| I²C | SDA 19, SCL 45: GT911 touch 0x5D |
| backlight | GPIO38, PWM |
| USB serial (CH340) | UART0: TX 43, RX 44 |

The relays some versions carry are not used.
