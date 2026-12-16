package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/feature/s3/transfermanager"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	patchv1alpha1 "github.com/uozalp/kangal-patch/api/v1alpha1"
)

const (
	importPollInterval = 15 * time.Second
	imageAvailableWait = 30 * time.Minute
)

// awsCloud implements cloud with the AWS SDK. The region comes from AWS_REGION.
type awsCloud struct {
	ec2    *ec2.Client
	s3     *s3.Client
	bucket string
}

func newAWS(ctx context.Context, bucket string) (*awsCloud, error) {
	cfg, err := awsconfig.LoadDefaultConfig(ctx)
	if err != nil {
		return nil, err
	}
	return &awsCloud{ec2: ec2.NewFromConfig(cfg), s3: s3.NewFromConfig(cfg), bucket: bucket}, nil
}

func tagFilters(tags map[string]string) []types.Filter {
	var filters []types.Filter
	for k, v := range tags {
		filters = append(filters, types.Filter{Name: aws.String("tag:" + k), Values: []string{v}})
	}
	return filters
}

func ec2Tags(tags map[string]string) []types.Tag {
	var out []types.Tag
	for k, v := range tags {
		out = append(out, types.Tag{Key: aws.String(k), Value: aws.String(v)})
	}
	return out
}

func (a *awsCloud) Images(ctx context.Context, tags map[string]string) ([]image, error) {
	var images []image
	p := ec2.NewDescribeImagesPaginator(a.ec2, &ec2.DescribeImagesInput{Owners: []string{"self"}, Filters: tagFilters(tags)})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to describe images: %w", err)
		}
		for _, img := range page.Images {
			created, _ := time.Parse(time.RFC3339, aws.ToString(img.CreationDate))
			i := image{id: aws.ToString(img.ImageId), created: created}
			for _, t := range img.Tags {
				if aws.ToString(t.Key) == patchv1alpha1.TagTalosVersion {
					i.version = aws.ToString(t.Value)
				}
			}
			images = append(images, i)
		}
	}
	return images, nil
}

func (a *awsCloud) Snapshot(ctx context.Context, tags map[string]string) (string, error) {
	out, err := a.ec2.DescribeSnapshots(ctx, &ec2.DescribeSnapshotsInput{
		OwnerIds: []string{"self"},
		Filters:  append(tagFilters(tags), types.Filter{Name: aws.String("status"), Values: []string{"completed"}}),
	})
	if err != nil {
		return "", fmt.Errorf("failed to describe snapshots: %w", err)
	}
	if len(out.Snapshots) == 0 {
		return "", nil
	}
	return aws.ToString(out.Snapshots[0].SnapshotId), nil
}

func (a *awsCloud) ImportSnapshot(ctx context.Context, key string, body io.Reader, tags map[string]string) (string, error) {
	if _, err := transfermanager.New(a.s3).UploadObject(ctx, &transfermanager.UploadObjectInput{Bucket: &a.bucket, Key: &key, Body: body}); err != nil {
		return "", fmt.Errorf("failed to upload s3://%s/%s: %w", a.bucket, key, err)
	}
	log.Printf("uploaded s3://%s/%s, starting the snapshot import", a.bucket, key)
	defer func() {
		if _, err := a.s3.DeleteObject(context.WithoutCancel(ctx), &s3.DeleteObjectInput{Bucket: &a.bucket, Key: &key}); err != nil {
			log.Printf("failed to delete s3://%s/%s: %v", a.bucket, key, err)
		}
	}()

	task, err := a.ec2.ImportSnapshot(ctx, &ec2.ImportSnapshotInput{
		Description:   aws.String(key),
		DiskContainer: &types.SnapshotDiskContainer{Format: aws.String("raw"), UserBucket: &types.UserBucket{S3Bucket: &a.bucket, S3Key: &key}},
	})
	if err != nil {
		return "", fmt.Errorf("failed to import snapshot: %w", err)
	}
	start, lastLogged, last := time.Now(), time.Time{}, ""
	for {
		out, err := a.ec2.DescribeImportSnapshotTasks(ctx, &ec2.DescribeImportSnapshotTasksInput{ImportTaskIds: []string{aws.ToString(task.ImportTaskId)}})
		if err != nil {
			return "", fmt.Errorf("failed to describe import task: %w", err)
		}
		if len(out.ImportSnapshotTasks) == 0 || out.ImportSnapshotTasks[0].SnapshotTaskDetail == nil {
			return "", errors.New("import task disappeared")
		}
		d := out.ImportSnapshotTasks[0].SnapshotTaskDetail
		switch aws.ToString(d.Status) {
		case "completed":
			id := aws.ToString(d.SnapshotId)
			if _, err := a.ec2.CreateTags(ctx, &ec2.CreateTagsInput{Resources: []string{id}, Tags: ec2Tags(tags)}); err != nil {
				return "", fmt.Errorf("failed to tag snapshot %s: %w", id, err)
			}
			return id, nil
		case "deleting", "deleted":
			return "", fmt.Errorf("import task %s failed: %s", aws.ToString(task.ImportTaskId), aws.ToString(d.StatusMessage))
		}
		// AWS reports the import coarsely (it sits at 19% for minutes), so log changes and, in between,
		// a line a minute with the elapsed time to show it is alive.
		state := aws.ToString(d.Status)
		if p := aws.ToString(d.Progress); p != "" {
			state += " " + p + "%"
		}
		if state != last || time.Since(lastLogged) >= time.Minute {
			log.Printf("import %s: %s (%s elapsed)", aws.ToString(task.ImportTaskId), state, time.Since(start).Round(time.Second))
			last, lastLogged = state, time.Now()
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(importPollInterval):
		}
	}
}

func (a *awsCloud) RegisterImage(ctx context.Context, name, arch, snapshotID string, tags map[string]string) (string, error) {
	ec2Arch := types.ArchitectureValuesX8664
	if arch == "arm64" {
		ec2Arch = types.ArchitectureValuesArm64
	}
	out, err := a.ec2.RegisterImage(ctx, &ec2.RegisterImageInput{
		Name:               &name,
		Architecture:       ec2Arch,
		RootDeviceName:     aws.String("/dev/xvda"),
		VirtualizationType: aws.String("hvm"),
		EnaSupport:         aws.Bool(true),
		BlockDeviceMappings: []types.BlockDeviceMapping{{
			DeviceName: aws.String("/dev/xvda"),
			Ebs:        &types.EbsBlockDevice{SnapshotId: &snapshotID, VolumeType: types.VolumeTypeGp3, DeleteOnTermination: aws.Bool(true)},
		}},
		TagSpecifications: []types.TagSpecification{{ResourceType: types.ResourceTypeImage, Tags: ec2Tags(tags)}},
	})
	if err != nil {
		return "", fmt.Errorf("failed to register image: %w", err)
	}
	id := aws.ToString(out.ImageId)
	if err := ec2.NewImageAvailableWaiter(a.ec2).Wait(ctx, &ec2.DescribeImagesInput{ImageIds: []string{id}}, imageAvailableWait); err != nil {
		return "", fmt.Errorf("image %s did not become available: %w", id, err)
	}
	return id, nil
}
