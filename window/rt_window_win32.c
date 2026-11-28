/**
 * Copyright (c) 2024, Evgeniy Morozov
 * All rights reserved.
 * This source code is licensed under the BSD-style license found in the
 * LICENSE file in the root directory of this source tree.
 */

#include "rt_window.h"

#include <stdio.h>
#include <stdlib.h>
#include <rt_colour.h>

#include <windows.h>

struct rt_window_s
{
    WNDCLASS cls;
    HWND window;

    size_t width, height;

    bool closed;
};

static LRESULT rt_win32_wnd_proc(HWND hWnd, UINT message, WPARAM wParam, LPARAM lParam);
static bool pump_messages(rt_window_t *window, bool blocking);
rt_window_t *rt_window_init(const char *window_title, size_t width, size_t height)
{
    rt_window_t *new_window = calloc(1, sizeof(rt_window_t));
    if (NULL == new_window)
    {
        return NULL;
    }

    // First, create a window class
    new_window->cls.lpfnWndProc = (WNDPROC)rt_win32_wnd_proc;
    new_window->cls.hInstance = GetModuleHandle(0);
    new_window->cls.lpszClassName = "rt_wnd";
    new_window->width = width;
    new_window->height = height;
    new_window->closed = false;

    // Then we should register it and get an atom which we can use to create a window later
    ATOM register_result = RegisterClassA(&new_window->cls);

    // Now we can create a windows with specified parameters
    new_window->window = CreateWindow(MAKEINTATOM(register_result), window_title, WS_OVERLAPPEDWINDOW, CW_USEDEFAULT, CW_USEDEFAULT,
                                      width, height, NULL, NULL, new_window->cls.hInstance, new_window);

    if (NULL == new_window->window)
    {
        UnregisterClassA("rt_wnd", new_window->cls.hInstance);
        free(new_window);

        new_window = NULL;
    }

    return new_window;
}

bool rt_window_show(rt_window_t *window)
{
    if (NULL == window || window->closed)
    {
        return false;
    }
    return ShowWindow(window->window, SW_NORMAL);
}

bool rt_window_poll(rt_window_t *window)
{
    if (NULL == window)
    {
        return false;
    }

    // Drain every already queued message so a close request is not stuck behind other
    // pending messages while the render progress loop is running.
    while (!window->closed)
    {
        MSG msg = {0};
        if (!PeekMessage(&msg, NULL, 0, 0, PM_REMOVE))
        {
            break;
        }

        if (WM_QUIT == msg.message)
        {
            window->closed = true;
            break;
        }

        TranslateMessage(&msg);
        DispatchMessage(&msg);
    }

    return !window->closed;
}

void rt_window_process(rt_window_t *window)
{
    if (NULL == window)
    {
        return;
    }
    while (!window->closed && pump_messages(window, true))
    {
    }
}

void rt_window_close(rt_window_t *window)
{
    if (NULL == window)
    {
        return;
    }

    if (!window->closed && NULL != window->window)
    {
        DestroyWindow(window->window);
        window->closed = true;
    }
    window->window = NULL;

    UnregisterClassA("rt_wnd", window->cls.hInstance);

    free(window);
}

static bool pump_messages(rt_window_t *window, bool blocking)
{
    MSG msg = {0};

    // In non-blocking mode only drain the messages that are already queued, so the caller
    // (e.g. the render progress loop) never stalls waiting for user input. A zero timeout
    // PeekMessage returns false when the queue is empty.
    if (blocking)
    {
        if (GetMessage(&msg, NULL, 0, 0) <= 0)
        {
            window->closed = true;
            return false;
        }
    }
    else if (!PeekMessage(&msg, NULL, 0, 0, PM_REMOVE))
    {
        return true;
    }

    if (WM_QUIT == msg.message)
    {
        window->closed = true;
        return false;
    }

    TranslateMessage(&msg);
    DispatchMessage(&msg);

    return true;
}

static RGBTRIPLE* convert_colour_to_bitmap(const colour_t *image, size_t width, size_t height, size_t samples_per_pixel, BITMAPINFO *bitmap_info)
{
    RGBTRIPLE *bitmap = calloc(width * height, sizeof(RGBTRIPLE));

    if (NULL == bitmap || NULL == bitmap_info)
    {
        free(bitmap);
        return NULL;
    }

    for (size_t i = 0; i < width * height; i++)
    {
        int r, g, b;
        rt_convert_to_rgb(image[i], samples_per_pixel, &r, &g, &b);
        bitmap[i].rgbtRed = r;
        bitmap[i].rgbtGreen = g;
        bitmap[i].rgbtBlue = b;
    }

    bitmap_info->bmiHeader.biSize = sizeof(BITMAPINFOHEADER);
    bitmap_info->bmiHeader.biWidth = (LONG)width;
    bitmap_info->bmiHeader.biHeight = (LONG)height;
    bitmap_info->bmiHeader.biPlanes = 1;
    bitmap_info->bmiHeader.biBitCount = 24;
    bitmap_info->bmiHeader.biCompression = BI_RGB;
    bitmap_info->bmiHeader.biSizeImage = 0;
    bitmap_info->bmiHeader.biXPelsPerMeter = 0;
    bitmap_info->bmiHeader.biYPelsPerMeter = 0;
    bitmap_info->bmiHeader.biClrUsed = 0;
    bitmap_info->bmiHeader.biClrImportant = 0;

    return bitmap;
}

bool rt_window_display_image(rt_window_t *window, colour_t *image, size_t width, size_t height, size_t samples_per_pixel)
{
    if (NULL == window || NULL == image || window->closed)
    {
        return false;
    }

    HDC dc = GetDC(window->window);
    int rasterCaps = GetDeviceCaps(dc, RASTERCAPS);

    BITMAPINFO bitmap_info;
    RGBTRIPLE *pixel_data = convert_colour_to_bitmap(image, width, height, samples_per_pixel, &bitmap_info);
    if (NULL == pixel_data)
    {
        fprintf(stderr, "Could not convert to RGBTRIPLE\n");
        ReleaseDC(window->window, dc);
        return false;
    }

    int res = 0;
    if (rasterCaps & RC_STRETCHDIB)
    {
        res = StretchDIBits(dc, 0, 0, window->width, window->height, 0, 0, width, height, pixel_data, &bitmap_info, DIB_RGB_COLORS, SRCCOPY);
    }
    else
    {
        res = SetDIBitsToDevice(dc, 0, 0, width, height, 0, 0, 0, height, pixel_data, &bitmap_info, DIB_RGB_COLORS);
    }

    if (!res)
    {
        fprintf(stderr, "SetDIBitsToDevice failed\n");
    }

    free(pixel_data);

    ReleaseDC(window->window, dc);

    return true;
}

static LRESULT rt_win32_wnd_proc(HWND hWnd, UINT message, WPARAM wParam, LPARAM lParam)
{
    // WM_NCCREATE is the first message that carries the creation parameter, so this is
    // where the window handle and its owner struct get associated.
    if (WM_NCCREATE == message)
    {
        CREATESTRUCT *create_struct = (CREATESTRUCT *)lParam;
        SetWindowLongPtr(hWnd, GWLP_USERDATA, (LONG_PTR)create_struct->lpCreateParams);
        return DefWindowProc(hWnd, message, wParam, lParam);
    }

    rt_window_t *window = (rt_window_t *)GetWindowLongPtr(hWnd, GWLP_USERDATA);

    // Dispatch the messages that can be received.
    switch (message)
    {
        case WM_CHAR:
            switch (wParam)
            {
                case 'q':
                    fprintf(stderr, "Q IS PRESSED\n");
                    break;
            }
            break;

        case WM_CLOSE:
            // Close immediately instead of asking for confirmation: the render loop polls
            // this message while it is running and must be able to observe the close
            // synchronously instead of blocking inside a modal dialog.
            DestroyWindow(hWnd);
            break;

        case WM_DESTROY:
            if (NULL != window)
            {
                window->closed = true;
            }
            PostQuitMessage(0);
            return 0;

        default:
            return DefWindowProc(hWnd, message, wParam, lParam);
    }
    return 0;
}
