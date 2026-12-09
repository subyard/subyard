"""Settings UI-dump helpers for the Android share lane: the lane clicks rows the device reports as
clickable, never a fixed point, and presses Wait on "isn't responding" dialogs."""
import re
import xml.etree.ElementTree as ElementTree

SETTINGS = 'com.android.settings'
BOUNDS = re.compile(r'\[(\d+),(\d+)\]\[(\d+),(\d+)\]')


def click_deadlines(clicked, frame_window, focus_window, slow_input):
    """Monotonic deadlines for a click's page frame and focused-window change. With slow input
    both must happen within one window measured from the click."""
    if slow_input:
        return clicked + frame_window, clicked + frame_window
    return clicked + frame_window, clicked + frame_window + focus_window


def anr_wait_button(dump):
    """Centre of the Wait button of an "isn't responding" dialog, or None."""
    for node in ElementTree.fromstring(dump).iter('node'):
        if node.get('resource-id') == 'android:id/aerr_wait' or (node.get('clickable') == 'true'
                                                                  and (node.get('text') or '').lower() == 'wait'):
            if match := BOUNDS.fullmatch(node.get('bounds') or ''):
                left, top, right, bottom = (int(value) for value in match.groups())
                return (left + right) // 2, (top + bottom) // 2
    return None


def clickable_entries(dump, width, height):
    """Settings list rows that accept a click, as (label, centre_x, centre_y) in device pixels."""
    entries = []
    for node in ElementTree.fromstring(dump).iter('node'):
        if (node.get('package') != SETTINGS or node.get('clickable') != 'true' or node.get('enabled') != 'true'
                or 'search' in (node.get('resource-id') or '').lower()):
            continue
        match = BOUNDS.fullmatch(node.get('bounds') or '')
        if not match:
            continue
        left, top, right, bottom = (int(value) for value in match.groups())
        # A list row spans most of the width below the header and above the navigation bar.
        if right - left < width // 2 or not height * 0.25 <= (top + bottom) / 2 <= height * 0.85:
            continue
        label = next((child.get('text') for child in node.iter('node') if child.get('text')), '')
        entries.append((label, (left + right) // 2, (top + bottom) // 2))
    return entries
