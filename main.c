/**
 * Copyright (c) 2020, Evgeniy Morozov
 * All rights reserved.
 * This source code is licensed under the BSD-style license found in the
 * LICENSE file in the root directory of this source tree.
 */

#include <stdio.h>

#include "hittables/rt_hittable_list.h"
#include "rt_camera.h"
#include "rt_skybox_simple.h"
#include <errno.h>
#include <string.h>
#include <scenes/rt_scenes.h>
#include <rt_thread_pool.h>
#include <assert.h>
#include <rt_sync.h>

#include <rt_window.h>
#include <stdatomic.h>

typedef colour_t (*render_fn_t)(const ray_t *ray, const rt_hittable_list_t *list, const rt_skybox_t *skybox,
                                int child_rays);

typedef struct worker_arg_s
{
    struct
    {
        vec3_t *pixels;
        int width;
        int height;
    } image;

    struct
    {
        int x_start;
        int y_start;

        int width;
        int height;
    } chunk;

    struct
    {
        int child_rays;
        long number_of_samples;
        render_fn_t render_function;
    } rendering;

    struct
    {
        const rt_hittable_list_t *world;
        const rt_skybox_t *skybox;
        const rt_camera_t *camera;
    } scene;

    struct
    {
        atomic_int *processed_chunks;
        // Shared with the main thread. Once set, workers stop rendering at the next
        // pixel boundary so the process can shut down without waiting for whole chunks.
        atomic_bool *cancelled;
        // Set by the worker only when the entire chunk was rendered. A chunk that was
        // cut short by cancellation is freed by the completion callback but must not be
        // counted towards the progress total.
        bool completed;
    } progress;
} worker_arg_t;

static void render_worker(void *args);
static void render_worker_complete(int status, void *args);
static bool render_chunk(vec3_t *image, int image_width, int image_height, long number_of_samples,
                         int child_rays, int column_start, int width, int row_start, int height,
                         const rt_hittable_list_t *world, const rt_skybox_t *skybox, const rt_camera_t *camera,
                         render_fn_t render_function, const atomic_bool *cancelled);

static void show_usage(const char *program_name, int err);

static colour_t ray_colour(const ray_t *ray, const rt_hittable_list_t *list, const rt_skybox_t *skybox, int child_rays)
{
    if (child_rays <= 0)
    {
        return colour(0, 0, 0);
    }

    rt_hit_record_t record;
    if (!rt_hittable_list_hit_test(list, ray, 0.001, INFINITY, &record))
    {
        return rt_skybox_value(skybox, ray);
    }

    ray_t scattered;
    colour_t attenuation;
    colour_t emitted = rt_material_emit(record.material, record.u, record.v, &record.p);
    if (rt_material_scatter(record.material, ray, &record, &attenuation, &scattered))
    {
        return vec3_sum(emitted, vec3_multiply(attenuation, ray_colour(&scattered, list, skybox, child_rays - 1)));
    }
    return emitted;
}

static colour_t ray_color_iterative(const ray_t *ray, const rt_hittable_list_t *list, const rt_skybox_t *skybox,
                                    int child_rays)
{
    colour_t resulting_color = colour(0, 0, 0);
    colour_t global_attenuation = colour(1, 1, 1);

    ray_t current_ray = *ray;

    for (int ray_hop = 0; ray_hop < child_rays; ray_hop++)
    {
        rt_hit_record_t record;
        if (!rt_hittable_list_hit_test(list, &current_ray, 0.001, INFINITY, &record))
        {
            vec3_add(&resulting_color, vec3_multiply(rt_skybox_value(skybox, &current_ray), global_attenuation));
            break;
        }

        colour_t emitted = rt_material_emit(record.material, record.u, record.v, &record.p);
        vec3_add(&resulting_color, vec3_multiply(emitted, global_attenuation));

        ray_t scattered;
        colour_t attenuation;
        bool ray_scattered = rt_material_scatter(record.material, &current_ray, &record, &attenuation, &scattered);
        global_attenuation = vec3_multiply(attenuation, global_attenuation);
        if (!ray_scattered)
        {
            break;
        }
        current_ray = scattered;
    }
    return resulting_color;
}

int main(int argc, char const *argv[])
{
    const char *number_of_samples_str = NULL;
    const char *scene_id_str = NULL;
    const char *file_name = NULL;
    const char *number_of_threads_str = NULL;
    const char *image_width_str = NULL;
    const char *image_height_str = NULL;
    bool verbose = false;
    bool render_recursive = true;

    rt_random_seed(RT_RANDOM_DEFAULT_SEED);

    // Parse console arguments
    for (int i = 1; i < argc; ++i)
    {
        if (0 == strcmp(argv[i], "-s") || 0 == strcmp(argv[i], "--samples"))
        {
            if (i + 1 >= argc)
            {
                fprintf(stderr, "Fatal error: Argument '%s' doesn't have a value\n", argv[i]);
                show_usage(argv[0], EXIT_FAILURE);
            }
            number_of_samples_str = argv[++i];
            continue;
        }
        else if (0 == strcmp(argv[i], "--scene"))
        {
            if (i + 1 >= argc)
            {
                fprintf(stderr, "Fatal error: Argument '%s' doesn't have a value\n", argv[i]);
                show_usage(argv[0], EXIT_FAILURE);
            }
            scene_id_str = argv[++i];
            continue;
        }
        else if (0 == strcmp(argv[i], "-v") || 0 == strcmp(argv[i], "--verbose"))
        {
            verbose = true;
            continue;
        }
        else if (0 == strcmp(argv[i], "-t") || 0 == strcmp(argv[i], "--threads"))
        {
            if (i + 1 >= argc)
            {
                fprintf(stderr, "Fatal error: Argument '%s' doesn't have a value\n", argv[i]);
                show_usage(argv[0], EXIT_FAILURE);
            }
            number_of_threads_str = argv[++i];
            continue;
        }
        else if (0 == strcmp(argv[i], "--width"))
        {
            if (i + 1 >= argc)
            {
                fprintf(stderr, "Fatal error: Argument '%s' doesn't have a value\n", argv[i]);
                show_usage(argv[0], EXIT_FAILURE);
            }
            image_width_str = argv[++i];
            continue;
        }
        else if (0 == strcmp(argv[i], "--height"))
        {
            if (i + 1 >= argc)
            {
                fprintf(stderr, "Fatal error: Argument '%s' doesn't have a value\n", argv[i]);
                show_usage(argv[0], EXIT_FAILURE);
            }
            image_height_str = argv[++i];
            continue;
        }
        else if (0 == strcmp(argv[i], "-h"))
        {
            show_usage(argv[0], EXIT_SUCCESS);
        }
        else if (0 == strcmp(argv[i], "-i"))
        {
            render_recursive = false;
            continue;
        }
        else if ('-' == *argv[i])
        {
            fprintf(stderr, "Fatal error: Unknown argument '%s'\n", argv[i]);
            show_usage(argv[0], EXIT_FAILURE);
        }
        else if (i + 1 < argc)
        {
            fprintf(stderr, "Fatal error: Too many positional arguments (1 expected)\n");
            show_usage(argv[0], EXIT_FAILURE);
        }
        file_name = argv[i];
    }

    if (verbose)
    {
        fprintf(stderr, "Non-parsed parameters:\n");
        fprintf(stderr, "\t- number of samples: %s\n", number_of_samples_str);
        fprintf(stderr, "\t- scene ID:          %s\n", scene_id_str);
        fprintf(stderr, "\t- number of threads: %s\n", number_of_threads_str);
        fprintf(stderr, "\t- image width:       %s\n", image_width_str);
        fprintf(stderr, "\t- image height:      %s\n", image_width_str);
        fprintf(stderr, "\t- file_name:         %s\n", file_name);
        fprintf(stderr, "\t- renderer:          %s\n", render_recursive ? "recursive" : "iterative");
    }

    // Parse resulting parameters
    long number_of_samples = 1000;
    if (NULL != number_of_samples_str)
    {
        char *end_ptr = NULL;
        number_of_samples = strtol(number_of_samples_str, &end_ptr, 10);
        if (*end_ptr != '\0')
        {
            fprintf(stderr, "Fatal error: Value of 'samples' is not a correct number\n");
            show_usage(argv[0], EXIT_FAILURE);
        }
    }
    rt_scene_id_t scene_id = RT_SCENE_SHOWCASE;
    if (NULL != scene_id_str)
    {
        scene_id = rt_scene_get_id_by_name(scene_id_str);
        if (RT_SCENE_NONE == scene_id)
        {
            fprintf(stderr, "Fatal error: Invalid scene identifier\n");
            show_usage(argv[0], EXIT_FAILURE);
        }
    }
    long number_of_threads = rt_sync_get_number_of_cores();
    if (NULL != number_of_threads_str)
    {
        char *end_ptr = NULL;
        number_of_threads = strtol(number_of_threads_str, &end_ptr, 10);
        if (*end_ptr != '\0')
        {
            fprintf(stderr, "Fatal error: Value of 'threads' is not a correct number\n");
            show_usage(argv[0], EXIT_FAILURE);
        }
    }
    int image_width = 320;
    if (NULL != image_width_str)
    {
        if (NULL == image_height_str)
        {
            fprintf(stderr, "Missing --height parameter. Image width should always be specified with height\n");
            show_usage(argv[0], EXIT_FAILURE);
        }
        char *end_ptr = NULL;
        image_width = (int)strtol(image_width_str, &end_ptr, 10);
        if (*end_ptr != '\0')
        {
            fprintf(stderr, "Fatal error: Value of 'width' is not a correct number\n");
            show_usage(argv[0], EXIT_FAILURE);
        }
    }
    int image_height = 320;
    if (NULL != image_height_str)
    {
        if (NULL == image_width_str)
        {
            fprintf(stderr, "Missing --width parameter. Image height should always be specified with width\n");
            show_usage(argv[0], EXIT_FAILURE);
        }
        char *end_ptr = NULL;
        image_height = (int)strtol(image_height_str, &end_ptr, 10);
        if (*end_ptr != '\0')
        {
            fprintf(stderr, "Fatal error: Value of 'height' is not a correct number\n");
            show_usage(argv[0], EXIT_FAILURE);
        }
    }
    render_fn_t render_function = ray_colour;
    if (!render_recursive)
    {
        render_function = ray_color_iterative;
    }

    if (number_of_threads <= 0)
    {
        fprintf(stderr, "Fatal error: Value of 'threads' must be a positive number\n");
        show_usage(argv[0], EXIT_FAILURE);
    }
    if (image_width <= 0 || image_height <= 0)
    {
        fprintf(stderr, "Fatal error: Image width and height must be positive\n");
        show_usage(argv[0], EXIT_FAILURE);
    }

    // All owned resources are declared here and released through the single cleanup
    // path below, so every early exit (file open failure, cancellation, allocation
    // failure) frees exactly what was allocated and never touches a NULL pointer.
    rt_window_t *window = NULL;
    rt_hittable_list_t *world = NULL;
    rt_skybox_t *skybox = NULL;
    rt_camera_t *camera = NULL;
    vec3_t *image = NULL;
    rt_thread_pool_t *thread_pool = NULL;
    FILE *out_file = NULL;
    bool out_file_owned = false;
    int exit_code = EXIT_FAILURE;

    if (verbose)
    {
        fprintf(stderr, "Parsed parameters:\n");
        fprintf(stderr, "\t- number of samples: %ld\n", number_of_samples);
        fprintf(stderr, "\t- scene ID:          %d\n", scene_id);
        fprintf(stderr, "\t- number of threads: %ld\n", number_of_threads);
        fprintf(stderr, "\t- image width:       %d\n", image_width);
        fprintf(stderr, "\t- image height:      %d\n", image_height);
        fprintf(stderr, "\t- file_name:         %s\n", file_name);
        fprintf(stderr, "\t- render function:   %s\n",
                render_function == ray_colour ? "ray_colour" : "ray_colour_iterative");
    }

    // Image parameters
    double ASPECT_RATIO = (double)image_width / image_height;
    const int CHILD_RAYS = 50;
    const int CHUNK_SIZE = 32;

    // Declare Camera parameters
    point3_t look_from, look_at;
    vec3_t up = point3(0, 1, 0);
    double focus_distance = 10.0, aperture = 0.0, vertical_fov = 40.0;

    // Select a scene from a pre-defined one
    switch (scene_id)
    {
        case RT_SCENE_RANDOM:
            look_from = point3(13, 2, 3);
            look_at = point3(0, 0, 0);
            aperture = 0.1;
            vertical_fov = 20.0;

            skybox = rt_skybox_new_gradient(colour(1, 1, 1), colour(0.5, 0.7, 1));
            world = rt_scene_random();
            break;

        case RT_SCENE_TWO_SPHERES:
            look_from = point3(13, 2, 3);
            look_at = point3(0, 0, 0);
            vertical_fov = 20.0;

            skybox = rt_skybox_new_gradient(colour(1, 1, 1), colour(0.5, 0.7, 1));
            world = rt_scene_two_spheres();
            break;

        case RT_SCENE_TWO_PERLIN_SPHERES:
            look_from = point3(13, 2, 3);
            look_at = point3(0, 0, 0);
            vertical_fov = 20.0;

            skybox = rt_skybox_new_gradient(colour(1, 1, 1), colour(0.5, 0.7, 1));
            world = rt_scene_two_perlin_spheres();
            break;

        case RT_SCENE_EARTH:
            look_from = point3(13, 2, 3);
            look_at = point3(0, 0, 0);
            vertical_fov = 20.0;

            skybox = rt_skybox_new_gradient(colour(1, 1, 1), colour(0.5, 0.7, 1));
            world = rt_scene_earth();
            break;

        case RT_SCENE_LIGHT_SAMPLE:
            look_from = point3(26, 3, 6);
            look_at = point3(0, 2, 0);
            vertical_fov = 20.0;

            skybox = rt_skybox_new_background(colour(0, 0, 0));
            world = rt_scene_light_sample();
            break;

        case RT_SCENE_CORNELL_BOX:
            look_from = point3(278, 278, -800);
            look_at = point3(278, 278, 0);

            skybox = rt_skybox_new_background(colour(0, 0, 0));
            world = rt_scene_cornell_box();
            break;

        case RT_SCENE_INSTANCE_TEST:
            look_from = point3(0, 5, -20);
            look_at = point3(0, 0, 0);
            vertical_fov = 20.0;

            skybox = rt_skybox_new_gradient(colour(1, 1, 1), colour(0.5, 0.7, 1));
            world = rt_scene_instance_test();
            break;

        case RT_SCENE_CORNELL_SMOKE:
            look_from = point3(278, 278, -800);
            look_at = point3(278, 278, 0);

            skybox = rt_skybox_new_background(colour(0, 0, 0));
            world = rt_scene_cornell_box_smoke_boxes();
            break;

        case RT_SCENE_SHOWCASE:
            look_from = point3(478, 278, -600);
            look_at = point3(278, 278, 0);

            skybox = rt_skybox_new_background(colour(0, 0, 0));
            world = rt_scene_showcase();
            break;

        case RT_SCENE_METAL_TEST:
            look_from = point3(0, 5, -10);
            look_at = point3(0, 2, 0);
            vertical_fov = 20.0;

            skybox = rt_skybox_new_gradient(colour(1, 1, 1), colour(0.5, 0.7, 1));
            world = rt_scene_metal_test();
            break;

        case RT_SCENE_NONE:
            fprintf(stderr, "Fatal error: scene id is undefined after parsing the parameters\n");
            goto cleanup;
    }

    camera = rt_camera_new(look_from, look_at, up, vertical_fov, ASPECT_RATIO, aperture, focus_distance, 0.0, 1.0);

    image = calloc((size_t)image_height * image_width, sizeof(vec3_t));
    if (NULL == image)
    {
        fprintf(stderr, "Fatal error: Unable to allocate the image buffer\n");
        goto cleanup;
    }

    out_file = stdout;
    if (NULL != file_name)
    {
        out_file = fopen(file_name, "w");
        if (NULL == out_file)
        {
            fprintf(stderr, "Fatal error: Unable to open file %s: %s\n", file_name, strerror(errno));
            goto cleanup;
        }
        out_file_owned = true;
    }

    window = rt_window_init(argv[0], image_width, image_height);
    if (NULL == window)
    {
        fprintf(stderr, "Fatal error: Unable to create a window\n");
        goto cleanup;
    }

    // Prepare a thread pool
    thread_pool = rt_tp_init((size_t)number_of_threads);
    if (NULL == thread_pool)
    {
        fprintf(stderr, "Fatal error: Unable to create a thread pool\n");
        goto cleanup;
    }

    if (verbose)
    {
        fprintf(stderr, "Rendering started\n");
        fflush(stderr);
    }

    // Distribute workers
    atomic_int processed_chunks;
    atomic_bool cancelled;
    atomic_init(&processed_chunks, 0);
    atomic_init(&cancelled, false);
    int chunks_per_row = (image_width + CHUNK_SIZE - 1) / CHUNK_SIZE;
    int chunks_per_column = (image_height + CHUNK_SIZE - 1) / CHUNK_SIZE;
    int number_of_chunks = chunks_per_row * chunks_per_column;
    if (number_of_chunks <= 0)
    {
        fprintf(stderr, "Fatal error: Image has no chunks to render\n");
        goto cleanup;
    }

    rt_window_show(window);
    rt_window_display_image(window, image, image_width, image_height, number_of_samples);

    bool scheduling_failed = false;
    for (int i = 0; i < chunks_per_column; ++i)
    {
        for (int j = 0; j < chunks_per_row; ++j)
        {
            worker_arg_t *arg = calloc(1, sizeof(worker_arg_t));
            if (NULL == arg)
            {
                fprintf(stderr, "\nFatal error: Unable to allocate a worker argument\n");
                scheduling_failed = true;
                break;
            }

            arg->scene.camera = camera;
            arg->scene.skybox = skybox;
            arg->scene.world = world;

            arg->rendering.number_of_samples = number_of_samples;
            arg->rendering.child_rays = CHILD_RAYS;
            arg->rendering.render_function = render_function;

            arg->chunk.x_start = j * CHUNK_SIZE;
            arg->chunk.y_start = i * CHUNK_SIZE;
            arg->chunk.width = image_width - j * CHUNK_SIZE < CHUNK_SIZE ? image_width - j * CHUNK_SIZE : CHUNK_SIZE;
            arg->chunk.height = image_height - i * CHUNK_SIZE < CHUNK_SIZE ? image_height - i * CHUNK_SIZE : CHUNK_SIZE;

            arg->image.pixels = image;
            arg->image.width = image_width;
            arg->image.height = image_height;

            arg->progress.processed_chunks = &processed_chunks;
            arg->progress.cancelled = &cancelled;
            arg->progress.completed = false;

            rt_tp_schedule_work(thread_pool, render_worker, arg, render_worker_complete);
        }

        if (scheduling_failed)
        {
            break;
        }
    }

    if (scheduling_failed)
    {
        // Tear down whatever was scheduled before bailing out so the queued arguments are
        // released (their completion callbacks run with a non-zero status).
        rt_tp_deinit(thread_pool, false);
        thread_pool = NULL;
        goto cleanup;
    }

    int last_processed_chunks = -1;
    bool rendering_complete = false;

    // Debug-only hook: if RT_CANCEL_AFTER_MS is set to a positive number of milliseconds,
    // act as if the window had been closed once that much wall time has elapsed. This is
    // how the cancellation path is exercised on headless/build-only runs. It does not
    // alter any command line argument.
    const char *cancel_after_ms_str = getenv("RT_CANCEL_AFTER_MS");
    long cancel_after_ms = (NULL != cancel_after_ms_str) ? strtol(cancel_after_ms_str, NULL, 10) : 0;
    long elapsed_polls = 0;

    while (true)
    {
        int current_processed_chunks = atomic_load(&processed_chunks);

        if (current_processed_chunks != last_processed_chunks)
        {
            int current_percentage = 100 * current_processed_chunks / number_of_chunks;
            fprintf(stderr, "\rProgress: %d/%d chunks (%3d%%)", current_processed_chunks, number_of_chunks,
                    current_percentage);
            fflush(stderr);

            if (current_processed_chunks < number_of_chunks)
            {
                rt_window_display_image(window, image, image_width, image_height, number_of_samples);
            }

            last_processed_chunks = current_processed_chunks;
        }

        if (current_processed_chunks >= number_of_chunks)
        {
            rendering_complete = true;
            break;
        }

        // Pump the window's event queue on the main thread. When the window is closed
        // mid-render, flag the cancellation and fall through to the shutdown path. The
        // flag is checked by every chunk at pixel granularity, so in-flight work stops
        // promptly; the thread pool is then torn down non-gracefully.
        bool window_open = rt_window_poll(window);
        bool timeout_cancel = cancel_after_ms > 0 && elapsed_polls >= cancel_after_ms;
        if (!window_open || timeout_cancel)
        {
            if (!window_open)
            {
                fprintf(stderr, "\nRendering cancelled: window was closed\n");
            }
            else
            {
                fprintf(stderr, "\nRendering cancelled: RT_CANCEL_AFTER_MS elapsed\n");
            }
            atomic_store(&cancelled, true);
            break;
        }

        rt_sync_sleep_ms(1);
        ++elapsed_polls;
    }

    // Tear the pool down before releasing anything the workers can touch. On cancellation
    // the pool is shut down non-gracefully: workers stop at the next pixel, and pending
    // work is discarded (its completion callback still frees the argument). On normal
    // completion the graceful path drains all queued items and joins every worker.
    rt_tp_deinit(thread_pool, rendering_complete);
    thread_pool = NULL;

    if (!rendering_complete)
    {
        fprintf(stderr, "\rProgress: %d/%d chunks (cancelled)\n", last_processed_chunks, number_of_chunks);
        fflush(stderr);
        exit_code = EXIT_FAILURE;
        goto cleanup;
    }

    fprintf(stderr, "\rProgress: %d/%d chunks (100%%)\n", number_of_chunks, number_of_chunks);

    rt_window_display_image(window, image, image_width, image_height, number_of_samples);
    rt_window_process(window);

    if (verbose)
    {
        fprintf(stderr, "\nRendering done, starting output to file\n");
        fflush(stderr);
    }

    // Output image to file
    fprintf(out_file, "P3\n%d %d\n255\n", image_width, image_height);
    for (int j = image_height - 1; j >= 0; --j)
    {
        for (int i = 0; i < image_width; ++i)
        {
            rt_write_colour(out_file, image[j * image_width + i], number_of_samples);
        }
    }
    if (out_file_owned)
    {
        fclose(out_file);
        out_file = NULL;
    }
    fprintf(stderr, "Done\n");
    fflush(stderr);

    exit_code = EXIT_SUCCESS;

cleanup:
    // Stop and release the thread pool before freeing anything it may still reference.
    // This also covers every path that bails out before the pool exists.
    if (NULL != thread_pool)
    {
        rt_tp_deinit(thread_pool, false);
    }

    if (NULL != window)
    {
        rt_window_close(window);
    }

    if (out_file_owned && NULL != out_file)
    {
        fclose(out_file);
    }

    free(image);
    if (NULL != camera)
    {
        rt_camera_delete(camera);
    }
    if (NULL != world)
    {
        rt_hittable_list_deinit(world);
    }
    if (NULL != skybox)
    {
        rt_skybox_delete(skybox);
    }

    return exit_code;
}

static void show_usage(const char *program_name, int err)
{
    // clang-format off
    fprintf(stderr, "Usage:\n");
    fprintf(stderr, "%s [-s|--samples N] [--scene SCENE] [-v|--verbose] [-t|--threads THREADS] [--width WIDTH] [--height HEIGHT] [-i] [output_file_name]\n", program_name);
    fprintf(stderr, "Options:\n");
    fprintf(stderr, "\t-s | --samples      <int>       Number of rays to cast for each pixel\n");
    fprintf(stderr, "\t--scene             <string>    ID of the scene to render. List of available scenes is printed below.\n");
    fprintf(stderr, "\t-t | --threads      <int>       Number of threads to utilize during rendering.\n");
    fprintf(stderr, "\t--width             <int>       Image width in pixels. Should be used with --height option.\n");
    fprintf(stderr, "\t--height            <int>       Image height in pixels. Should be used with --width option.\n");
    fprintf(stderr, "\t-v | --verbose                  Enable verbose output\n");
    fprintf(stderr, "\t-h                              Show this message and exit\n");
    fprintf(stderr, "\t-i                              Use iterative rendering loop instead of recursive\n");
    fprintf(stderr, "Positional arguments:\n");
    fprintf(stderr, "\toutput_file_name                Name of the output file. Outputs image to console if not specified.\n");
    fprintf(stderr, "Available scenes:\n");
    rt_scene_print_scenes_info(stderr);
    // clang-format on

    exit(err);
}

static bool render_chunk(vec3_t *image, int image_width, int image_height, long number_of_samples,
                         int child_rays, int column_start, int width, int row_start, int height,
                         const rt_hittable_list_t *world, const rt_skybox_t *skybox, const rt_camera_t *camera,
                         render_fn_t render_function, const atomic_bool *cancelled)
{
    for (int j = row_start + height - 1; j >= row_start; --j)
    {
        for (int i = column_start; i < column_start + width; ++i)
        {
            // Check for cancellation once per pixel: fine enough to stop promptly without
            // adding an atomic read to the inner sample loop.
            if (atomic_load(cancelled))
            {
                return false;
            }

            colour_t pixel = colour(0, 0, 0);
            for (int s = 0; s < number_of_samples; ++s)
            {
                double u = (double)(i + rt_random_double(0, 1)) / (image_width - 1);
                double v = (double)(j + rt_random_double(0, 1)) / (image_height - 1);

                ray_t ray = rt_camera_get_ray(camera, u, v);
                vec3_add(&pixel, render_function(&ray, world, skybox, child_rays));
            }
            image[j * image_width + i] = pixel;
        }
    }

    return true;
}

static void render_worker(void *args)
{
    worker_arg_t *worker_arg = args;
    assert(NULL != worker_arg);

    worker_arg->progress.completed =
        render_chunk(worker_arg->image.pixels, worker_arg->image.width, worker_arg->image.height,
                     worker_arg->rendering.number_of_samples, worker_arg->rendering.child_rays,
                     worker_arg->chunk.x_start, worker_arg->chunk.width, worker_arg->chunk.y_start,
                     worker_arg->chunk.height, worker_arg->scene.world, worker_arg->scene.skybox,
                     worker_arg->scene.camera, worker_arg->rendering.render_function, worker_arg->progress.cancelled);
}

static void render_worker_complete(int status, void *args)
{
    worker_arg_t *worker_arg = args;
    assert(NULL != worker_arg);

    // The progress counter is incremented exactly when a chunk was fully rendered. Items
    // that were discarded by the pool (status != 0) or cut short by cancellation were not
    // completed and must not be counted -- otherwise the total could overshoot or the
    // loop could wait for work that will never finish.
    if (0 == status && worker_arg->progress.completed)
    {
        atomic_fetch_add(worker_arg->progress.processed_chunks, 1);
    }

    free(worker_arg);
}
